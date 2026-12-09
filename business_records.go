//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

type businessPartnerFunding struct {
	Shared          int64 `json:"shared"`
	Private         int64 `json:"private"`
	Sent            int64 `json:"sent"`
	Received        int64 `json:"received"`
	SharedTransfers int64 `json:"shared_transfers"`
}

func businessPartnerName(name string) string {
	name = strings.TrimSpace(name)
	if strings.EqualFold(name, "shop") || strings.EqualFold(name, "shop account") {
		return ""
	}
	return name
}

func recordPartnerFunding(partners map[string]businessPartnerFunding, e businessEntry) {
	update := func(name string, adjust func(*businessPartnerFunding)) {
		name = businessPartnerName(name)
		if name == "" {
			return
		}
		for existing := range partners {
			if strings.EqualFold(name, existing) {
				name = existing
				break
			}
		}
		row := partners[name]
		adjust(&row)
		partners[name] = row
	}
	if e.Kind == "transfer" {
		update(e.PaidBy, func(p *businessPartnerFunding) {
			p.Sent += e.Amount
			p.SharedTransfers += e.Amount
		})
		update(e.To, func(p *businessPartnerFunding) {
			p.Received += e.Amount
			p.SharedTransfers -= e.Amount
		})
	} else if e.Shared {
		update(e.PaidBy, func(p *businessPartnerFunding) { p.Shared += e.Amount })
	} else {
		update(e.PaidBy, func(p *businessPartnerFunding) { p.Private += e.Amount })
	}
}

type businessRecordFilter struct {
	Kind   string `json:"kind"`
	Scope  string `json:"scope"`
	Class  string `json:"class"`
	Query  string `json:"query"`
	Review bool   `json:"review"`
}

func businessFilterQuery(query url.Values) businessRecordFilter {
	return businessRecordFilter{Kind: query.Get("kind"), Scope: query.Get("scope"), Class: query.Get("class"), Query: query.Get("query"), Review: query.Get("review") == "true"}
}

func (f businessRecordFilter) matches(row businessEntry) bool {
	if row.Kind != f.Kind {
		return false
	}
	if row.Kind == "expense" {
		if (f.Scope == "shared" && !row.Shared) || (f.Scope == "private" && row.Shared) {
			return false
		}
		if f.Class != "" && f.Class != row.Class {
			return false
		}
		if f.Review && row.Class != "review" && row.Date != "" {
			return false
		}
	}
	needle := strings.ToLower(strings.TrimSpace(f.Query))
	return needle == "" || strings.Contains(strings.ToLower(strings.Join([]string{row.Detail, row.Category, row.PaidBy, row.To, row.Location, row.AssetID}, " ")), needle)
}

func (s *businessStore) records(w http.ResponseWriter, r *http.Request) {
	f := businessFilterQuery(r.URL.Query())
	if !slices.Contains([]string{"expense", "transfer", "asset"}, f.Kind) {
		businessError(w, 400, errors.New("select a record type"))
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit == 0 {
		limit = 20
	}
	if limit < 1 || limit > 10000 {
		businessError(w, 400, errors.New("choose a page size from 1 to 10,000"))
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	s.mu.Lock()
	ledger, err := s.load()
	s.mu.Unlock()
	if err != nil {
		businessError(w, 500, err)
		return
	}
	rows := make([]businessEntry, 0)
	payers := map[string]bool{"Shop Account": true}
	for _, row := range ledger.Entries {
		for _, name := range []string{row.PaidBy, row.To} {
			if name != "" {
				payers[name] = true
			}
		}
		if f.matches(row) {
			rows = append(rows, row)
		}
	}
	slices.Reverse(rows)
	slices.SortStableFunc(rows, func(a, b businessEntry) int { return strings.Compare(b.Date, a.Date) })
	pages := max(1, (len(rows)+limit-1)/limit)
	page = min(max(1, page), pages)
	from := (page - 1) * limit
	names := make([]string, 0, len(payers))
	for name := range payers {
		names = append(names, name)
	}
	slices.Sort(names)
	writeJSON(w, 200, map[string]any{
		"rows": rows[from:min(from+limit, len(rows))], "total": len(rows), "page": page, "pages": pages,
		"revision": reconcileDigest(ledger), "payers": names,
	})
}

func (s *businessStore) classify(w http.ResponseWriter, r *http.Request) {
	var selection struct {
		Revision string               `json:"revision"`
		IDs      []string             `json:"ids"`
		All      bool                 `json:"all"`
		Filter   businessRecordFilter `json:"filter"`
		Class    string               `json:"class"`
		Category string               `json:"category"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&selection) != nil {
		businessError(w, 400, errors.New("invalid bulk edit"))
		return
	}
	selection.Category = strings.TrimSpace(selection.Category)
	if (selection.Class == "" && selection.Category == "") ||
		(selection.Class != "" && !slices.Contains([]string{"operating", "investment", "review"}, selection.Class)) ||
		len(selection.Category) > 100 || selection.All && selection.Filter.Kind != "expense" || !selection.All && len(selection.IDs) == 0 {
		businessError(w, 400, errors.New("select expenses and enter a valid category or classification"))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ledger, err := s.load()
	if err != nil {
		businessError(w, 500, err)
		return
	}
	if selection.Revision != reconcileDigest(ledger) {
		businessError(w, 409, errors.New("business records changed; refresh before applying a bulk edit"))
		return
	}
	ids := map[string]bool{}
	for _, id := range selection.IDs {
		ids[id] = true
	}
	version := nextBusinessVersion(ledger)
	count := 0
	for i := range ledger.Entries {
		row := &ledger.Entries[i]
		matches := ids[row.ID]
		if selection.All {
			matches = selection.Filter.matches(*row)
		}
		if row.Kind != "expense" || !matches {
			continue
		}
		previous := *row
		if selection.Class != "" {
			row.Class = selection.Class
		}
		if selection.Category != "" {
			row.Category = selection.Category
		}
		if *row != previous {
			row.Version = version
			count++
		}
	}
	if count > 0 {
		if err := s.save(ledger); err != nil {
			businessError(w, 500, err)
			return
		}
		s.requestBusinessSync()
	}
	writeJSON(w, 200, map[string]int{"updated": count})
}
