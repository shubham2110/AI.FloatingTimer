//go:build windows

package main

import (
	"encoding/json"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
)

const defaultFaroCollectorURL = "https://faro-collector-prod-ap-south-1.grafana.net/collect/b4e56d24191923afb83fa6276abf4ee6"

var faroCollectorURL = defaultFaroCollectorURL
var faroPath = regexp.MustCompile(`^/collect/[a-zA-Z0-9_-]+$`)

func validFaroCollector(value string) bool {
	endpoint, err := url.Parse(value)
	return err == nil && endpoint.Scheme == "https" && endpoint.User == nil && endpoint.Port() == "" &&
		strings.HasPrefix(endpoint.Hostname(), "faro-collector-") && strings.HasSuffix(endpoint.Hostname(), ".grafana.net") &&
		faroPath.MatchString(endpoint.Path) && endpoint.RawQuery == "" && endpoint.Fragment == ""
}

func loadFaroCollector() {
	file, err := os.Open(appDataPath("grafana-telemetry.json"))
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		logf("telemetry", "could not open Faro settings")
		return
	}
	defer file.Close()
	var config struct {
		Collector string `json:"collector"`
	}
	if err := json.NewDecoder(io.LimitReader(file, 4096)).Decode(&config); err != nil || !validFaroCollector(config.Collector) {
		logf("telemetry", "invalid Faro collector configuration")
		return
	}
	faroCollectorURL = config.Collector
}
