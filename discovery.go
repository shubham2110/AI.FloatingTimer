//go:build windows

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"overlay-timer/internal/httpcheck"
)

type NodeIdentity struct {
	PricingCategories []string        `json:"pricing_categories"`
	PricingGroup      string          `json:"pricing_group,omitempty"`
	Service           string          `json:"service"`
	Name              string          `json:"name"`
	TimerPort         int             `json:"timer_port"`
	UIPort            int             `json:"ui_port"`
	Timers            []TimerIdentity `json:"timers,omitempty"`
}

type TimerIdentity struct {
	PricingCategories []string         `json:"pricing_categories"`
	PricingGroup      string           `json:"pricing_group,omitempty"`
	ID                string           `json:"id"`
	Name              string           `json:"name"`
	Path              string           `json:"path"`
	SpecialCommands   []SpecialCommand `json:"special_commands"`
}

func localNodeIdentity() NodeIdentity {
	identity := NodeIdentity{PricingCategories: appConfig.PricingCategories, PricingGroup: appConfig.PricingGroup, Service: "overlay-timer", Name: configuredFriendlyName(), TimerPort: appConfig.TimerPort, UIPort: appConfig.UIDiscoveryPort}
	identity.Timers = []TimerIdentity{{ID: "", Name: identity.Name, Path: "", SpecialCommands: specialCommandLabels(appConfig.SpecialCommands)}}
	for _, timer := range virtualTimerList() {
		identity.Timers = append(identity.Timers, TimerIdentity{PricingCategories: timer.Config.PricingCategories, PricingGroup: timer.Config.PricingGroup, ID: timer.Config.ID, Name: editedName("/"+timer.Config.ID, timer.Config.Name), Path: "/" + timer.Config.ID, SpecialCommands: specialCommandLabels(timer.Config.SpecialCommands)})
	}
	if cfg := livePricing.Load(); cfg != nil {
		identity.PricingGroup, identity.PricingCategories = cfg.Group, cfg.Categories
		for i, t := range identity.Timers {
			pricing := cfg.forPath(t.Path)
			identity.Timers[i].PricingGroup = pricing.Group
			identity.Timers[i].PricingCategories = pricing.Categories
		}
	}
	return identity
}

func identityPCs(address string, identity NodeIdentity) []PC {
	pcs := []PC{{Owner: identity.Name, ID: stablePCID(address), Name: identity.Name, Address: address, PricingCategories: identity.PricingCategories, PricingGroup: identity.PricingGroup, UIPort: identity.UIPort}}
	seen := map[string]bool{"": true}
	for _, timer := range identity.Timers {
		if timer.ID == "" && timer.Path == "" && timer.Name != "" {
			pcs[0].Name = timer.Name
		}
		if seen[timer.ID] || !isNumericID(timer.ID) || timer.Path != "/"+timer.ID {
			continue
		}
		seen[timer.ID] = true
		name := timer.Name
		if strings.TrimSpace(name) == "" {
			name = "Agent " + timer.ID
		}
		timerAddress := address + timer.Path
		cats := timer.PricingCategories
		if len(cats) == 0 && timer.PricingGroup == "" {
			cats = identity.PricingCategories
		}
		group := timer.PricingGroup
		if group == "" {
			group = identity.PricingGroup
		}
		pcs = append(pcs, PC{Owner: identity.Name, ID: stablePCID(timerAddress), Name: name, Address: timerAddress, PricingCategories: cats, PricingGroup: group, UIPort: identity.UIPort})
	}
	return pcs
}

type DiscoveryResult struct {
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	LeaderIP   string    `json:"leader_ip"`
	Scanned    int       `json:"scanned"`
	Found      int       `json:"found"`
	HostsFound int       `json:"hosts_found"`
	Error      string    `json:"error,omitempty"`
}

var discoveryState = struct {
	sync.Mutex
	running bool
	last    DiscoveryResult
}{}

func stablePCID(address string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimRight(address, "/"))))
	return hex.EncodeToString(sum[:8])
}

func localIPv4s() []net.IP {
	addresses, _ := net.InterfaceAddrs()
	var result []net.IP
	for _, address := range addresses {
		ip, _, err := net.ParseCIDR(address.String())
		if err == nil && ip.To4() != nil && !ip.IsLoopback() && !excludedHost(ip.String()) {
			result = append(result, ip.To4())
		}
	}
	sort.Slice(result, func(i, j int) bool { return bytesToUint32(result[i]) < bytesToUint32(result[j]) })
	return result
}

func bytesToUint32(ip net.IP) uint32 {
	v := ip.To4()
	if v == nil {
		return ^uint32(0)
	}
	return uint32(v[0])<<24 | uint32(v[1])<<16 | uint32(v[2])<<8 | uint32(v[3])
}

func localRegistryPC() PC {
	host := "127.0.0.1"
	if ips := localIPv4s(); len(ips) > 0 {
		host = ips[0].String()
	}
	address := fmt.Sprintf("http://%s:%d", host, appConfig.TimerPort)
	return PC{Owner: configuredFriendlyName(), ID: stablePCID(address), Name: configuredFriendlyName(), Address: address, UIPort: appConfig.UIDiscoveryPort}
}

func observeLocalTimers() {
	for _, pc := range identityPCs(localRegistryPC().Address, localNodeIdentity()) {
		observePC(pc)
	}
}

// A direct probe supplies liveness, never a new metadata revision.
func observePC(pc PC) {
	pc.LastSeen = time.Now().UTC()
	if _, err := store.merge([]PC{pc}); err != nil {
		logf("registry", "could not save observation: %v", err)
	}
}

func registerDiscoveryHandlers(mux *http.ServeMux) {
	mux.HandleFunc("/api/discovery/ranges", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
			return
		}
		writeJSON(w, http.StatusOK, map[string][]string{"ranges": configuredRangeStrings()})
	})
	mux.HandleFunc("/api/node", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, 405, map[string]string{"error": "GET required"})
			return
		}
		writeJSON(w, 200, localNodeIdentity())
	})
	mux.HandleFunc("/api/discovery/status", func(w http.ResponseWriter, r *http.Request) {
		discoveryState.Lock()
		result, running := discoveryState.last, discoveryState.running
		discoveryState.Unlock()
		writeJSON(w, 200, map[string]interface{}{"running": running, "last": result, "leader_ip": result.LeaderIP})
	})
	mux.HandleFunc("/api/discovery/run", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		var request struct {
			CIDRRanges []string `json:"cidr_ranges"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&request); err != nil && err != io.EOF {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid discovery ranges"})
			return
		}
		var ranges []string
		if len(request.CIDRRanges) > 0 {
			var err error
			ranges, err = validateDiscoveryRanges(request.CIDRRanges)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		if !beginDiscovery() {
			writeJSON(w, 409, map[string]string{"error": "discovery already running"})
			return
		}
		discoveryState.Lock()
		discoveryState.last = DiscoveryResult{}
		discoveryState.Unlock()
		go performDiscoveryWithRanges(true, ranges)
		writeJSON(w, 202, map[string]string{"status": "started"})
	})
	mux.HandleFunc("/api/discovery/clean-unselected", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", 405)
			return
		}
		n, err := store.cleanUnselected()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, 200, map[string]int{"removed": n})
	})
	mux.HandleFunc("/api/discovery/clean-offline", cleanOfflineHandler)
	mux.HandleFunc("/api/discovery/peers", discoveryPeersHandler)
	mux.HandleFunc("/api/discovery/distribute", distributeHandler)
}

func discoveryPeersHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, store.active())
	case http.MethodPost:
		var peers []PC
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&peers); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid peer list"})
			return
		}
		changed, err := store.merge(peers)
		if err != nil {
			logf("registry", "peer merge failed: %v", err)
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"status": "success", "changed": changed})
	default:
		writeJSON(w, 405, map[string]string{"error": "GET or POST required"})
	}
}

func startDiscoveryScheduler() {
	if !appConfig.Discovery.Enabled {
		return
	}
	go func() {
		time.Sleep(3 * time.Second)
		periodicDiscovery()
		ticker := time.NewTicker(time.Duration(appConfig.Discovery.IntervalSeconds) * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			periodicDiscovery()
		}
	}()
}

func periodicDiscovery() {
	observeLocalTimers()
	leader := discoveryLeaderIP()
	own := localIPv4s()
	if len(own) > 0 && leader == own[0].String() {
		if beginDiscovery() {
			go performDiscovery(false)
		}
		return
	}
	if leader != "" {
		pullPeers(leader)
	}
}

func beginDiscovery() bool {
	discoveryState.Lock()
	defer discoveryState.Unlock()
	if discoveryState.running {
		return false
	}
	discoveryState.running = true
	return true
}

func discoveryLeaderIP() string {
	candidates := localIPv4s()
	blocked := blockedDiscoveryHosts()
	for _, peer := range store.active() {
		u, err := url.Parse(peer.Address)
		if err != nil {
			continue
		}
		ip := net.ParseIP(u.Hostname())
		if ip != nil && ip.To4() != nil {
			candidates = append(candidates, ip.To4())
		}
	}
	if len(candidates) == 0 {
		return ""
	}
	sort.Slice(candidates, func(i, j int) bool { return bytesToUint32(candidates[i]) < bytesToUint32(candidates[j]) })
	// Prefer the lowest candidate whose UI identity responds; own addresses are always eligible.
	own := map[string]bool{}
	for _, ip := range localIPv4s() {
		own[ip.String()] = true
	}
	for _, ip := range candidates {
		if blocked[ip.String()] {
			continue
		}
		if own[ip.String()] || uiNodeReachable(ip.String(), uiPortForHost(ip.String())) {
			return ip.String()
		}
	}
	return ""
}

func uiPortForHost(host string) int {
	for _, peer := range store.active() {
		u, err := url.Parse(peer.Address)
		if err == nil && u.Hostname() == host && peer.UIPort > 0 {
			return peer.UIPort
		}
	}
	return appConfig.UIDiscoveryPort
}

func uiNodeReachable(host string, port int) bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(appConfig.Discovery.ConnectTimeoutMilliseconds)*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://%s:%d/api/node", host, port), nil)
	response, err := monitoredHTTPDo(req, "discovery-node", "")
	if err != nil {
		return false
	}
	defer response.Body.Close()
	return response.StatusCode == http.StatusOK
}

func validateDiscoveryRanges(ranges []string) ([]string, error) {
	validated := make([]string, 0, len(ranges))
	seen := make(map[string]bool, len(ranges))
	for _, raw := range ranges {
		value := strings.TrimSpace(raw)
		_, network, err := net.ParseCIDR(value)
		if err != nil {
			return nil, fmt.Errorf("invalid IP range %q; enter IPv4 CIDR such as 192.168.1.0/24", value)
		}
		ones, bits := network.Mask.Size()
		if bits != 32 || ones < 20 {
			return nil, fmt.Errorf("IP range %q is unsupported; use an IPv4 CIDR from /20 through /32", value)
		}
		canonical := network.String()
		if !seen[canonical] {
			validated = append(validated, canonical)
			seen[canonical] = true
		}
	}
	if len(validated) == 0 {
		return nil, fmt.Errorf("enter at least one IPv4 CIDR range")
	}
	return validated, nil
}

func networksForRanges(ranges []string) []*net.IPNet {
	useLocalDefaults := ranges == nil
	if ranges == nil {
		ranges = appConfig.Discovery.CIDRRanges
	}
	var networks []*net.IPNet
	for _, raw := range ranges {
		ip, network, err := net.ParseCIDR(strings.TrimSpace(raw))
		if err == nil && ip.To4() != nil {
			networks = append(networks, network)
		}
	}
	if len(networks) == 0 && useLocalDefaults {
		for _, ip := range localIPv4s() {
			_, network, _ := net.ParseCIDR(ip.String() + "/24")
			networks = append(networks, network)
		}
	}
	return networks
}

func configuredNetworks() []*net.IPNet { return networksForRanges(nil) }

func configuredRangeStrings() []string {
	networks := configuredNetworks()
	ranges := make([]string, 0, len(networks))
	for _, network := range networks {
		ranges = append(ranges, network.String())
	}
	return ranges
}

func hostsForNetworks() []string { return discoveryHosts(blockedDiscoveryHosts()) }

func discoveryHosts(blocked map[string]bool) []string {
	return discoveryHostsInNetworks(blocked, configuredNetworks())
}

func discoveryHostsInNetworks(blocked map[string]bool, networks []*net.IPNet) []string {
	seen := map[string]bool{}
	var hosts []string
	for _, network := range networks {
		ones, bits := network.Mask.Size()
		if bits != 32 || ones < 20 {
			continue
		}
		base := bytesToUint32(network.IP)
		count := uint32(1) << uint32(32-ones)
		if count > 4096 {
			count = 4096
		}
		for i := uint32(1); i+1 < count; i++ {
			value := base + i
			host := fmt.Sprintf("%d.%d.%d.%d", byte(value>>24), byte(value>>16), byte(value>>8), byte(value))
			if !excludedHost(host) && !seen[host] && !blocked[host] {
				seen[host] = true
				hosts = append(hosts, host)
			}
		}
	}
	return hosts
}

func performDiscovery(manual bool) {
	performDiscoveryWithRanges(manual, nil)
}

func performDiscoveryWithRanges(manual bool, ranges []string) {
	result := DiscoveryResult{StartedAt: time.Now()}
	if !manual {
		result.LeaderIP = discoveryLeaderIP()
	}
	defer func() {
		result.FinishedAt = time.Now()
		discoveryState.Lock()
		discoveryState.running = false
		discoveryState.last = result
		discoveryState.Unlock()
	}()
	targets := map[string]bool{}
	blocked := map[string]bool{}
	if !manual {
		blocked = blockedDiscoveryHosts()
	}
	networks := configuredNetworks()
	if ranges != nil {
		networks = networksForRanges(ranges)
	}
	for _, host := range discoveryHostsInNetworks(blocked, networks) {
		targets[fmt.Sprintf("http://%s:%d", host, appConfig.TimerPort)] = true
	}
	if manual {
		for _, pc := range store.snapshot() {
			u, err := url.Parse(pc.Address)
			if err == nil && !excludedAddress(pc.Address) {
				targets[u.Scheme+"://"+u.Host] = true
			}
		}
	}
	var hosts []string
	for endpoint := range targets {
		hosts = append(hosts, endpoint)
	}
	result.Scanned = len(hosts)
	workers := appConfig.Discovery.MaximumConcurrency
	jobs := make(chan string)
	found := make(chan []PC, len(hosts))
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for host := range jobs {
				if pcs, ok := probeTimerEndpoint(host); ok {
					found <- pcs
				}
			}
		}()
	}
	go func() {
		for _, host := range hosts {
			jobs <- host
		}
		close(jobs)
		wg.Wait()
		close(found)
	}()
	live := map[string]PC{}
	for _, pc := range identityPCs(localRegistryPC().Address, localNodeIdentity()) {
		live[pc.Address] = pc
	}
	for pcs := range found {
		result.HostsFound++
		result.Found += len(pcs)
		for _, pc := range pcs {
			live[pc.Address] = pc
			if !manual {
				observePC(pc)
			}
		}
		if !manual {
			pullPeersFromPC(pcs[0])
		}
	}
	if manual {
		if err := store.replaceDiscovery(live); err != nil {
			result.Error = err.Error()
		}
		return
	}
	store.Lock()
	previous := append([]PC(nil), store.PCs...)
	changed := false
	for i, pc := range store.PCs {
		observed, seen := live[pc.Address]
		if seen {
			store.PCs[i].Missing = false
			store.PCs[i].PricingCategories = observed.PricingCategories
			store.PCs[i].PricingGroup = observed.PricingGroup
		}
		if !reflect.DeepEqual(store.PCs[i], pc) {
			changed = true
		}
	}
	if changed {
		if err := store.commitLocked(previous); err != nil {
			result.Error = err.Error()
		}
	}
	store.Unlock()
	logf("discovery", "complete manual=%v scanned=%d hosts=%d timers=%d", manual, result.Scanned, result.HostsFound, result.Found)
}

func probeTimerEndpoint(address string) ([]PC, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(appConfig.Discovery.ConnectTimeoutMilliseconds)*time.Millisecond)
	defer cancel()
	u, err := url.Parse(address)
	if err != nil {
		return nil, false
	}
	host := u.Hostname()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, address+"/identity", nil)
	response, err := monitoredHTTPDo(req, "discovery-identity", "")
	if err != nil {
		return nil, false
	}
	defer response.Body.Close()
	var identity NodeIdentity
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode != http.StatusOK || readErr != nil ||
		httpcheck.DecodeJSON(body, response.Header.Get("Content-Type"), &identity) != nil ||
		identity.Service != "overlay-timer" || identity.TimerPort < 0 ||
		identity.TimerPort > 65535 || identity.UIPort < 0 || identity.UIPort > 65535 {
		return nil, false
	}
	if identity.TimerPort > 0 {
		address = "http://" + net.JoinHostPort(host, strconv.Itoa(identity.TimerPort))
	}
	return identityPCs(address, identity), true
}

func pullPeers(host string) {
	pullPeersURL(fmt.Sprintf("http://%s:%d/api/discovery/peers", host, uiPortForHost(host)))
}
func peerEndpoint(pc PC) string {
	u, err := url.Parse(pc.Address)
	if err != nil {
		return ""
	}
	port := pc.UIPort
	if port < 1 {
		port = appConfig.UIDiscoveryPort
	}
	return "http://" + net.JoinHostPort(u.Hostname(), fmt.Sprint(port)) + "/api/discovery/peers"
}

func pullPeersFromPC(pc PC) { pullPeersURL(peerEndpoint(pc)) }

func pullPeersURL(endpoint string) {
	request, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		logf("discovery", "could not create peer-list request: %v", err)
		return
	}
	response, err := monitoredHTTPDo(request, "discovery-peer-list", "")
	if err != nil {
		return
	}
	defer response.Body.Close()
	var peers []PC
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode == http.StatusOK && err == nil &&
		httpcheck.DecodeJSON(body, response.Header.Get("Content-Type"), &peers) == nil {
		if _, err := store.merge(peers); err != nil {
			logf("registry", "peer merge failed: %v", err)
		}
	}
}

// A disabled virtual timer never blocks its host. A disabled root timer only
// blocks scanning when no active sibling needs that host. Resolve aliases once.
func blockedDiscoveryHosts() map[string]bool {
	blocked := map[string]bool{}
	active := map[string]bool{}
	resolved := map[string][]string{}
	for _, pc := range store.snapshot() {
		u, err := url.Parse(pc.Address)
		if err != nil {
			continue
		}
		host := u.Hostname()
		keys, ok := resolved[host]
		if !ok {
			keys = []string{host}
			if net.ParseIP(host) == nil {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				addresses, _ := net.DefaultResolver.LookupIPAddr(ctx, host)
				cancel()
				for _, address := range addresses {
					keys = append(keys, address.IP.String())
				}
			}
			resolved[host] = keys
		}
		for _, key := range keys {
			if !pc.Inactive && !pc.Deleted {
				active[key] = true
			} else if u.Path == "" || u.Path == "/" {
				blocked[key] = true
			}
		}
	}
	for host := range active {
		delete(blocked, host)
	}
	return blocked
}
