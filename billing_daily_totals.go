//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

const dailyTotalsVersion = 1

type dailyTotalsCache struct {
	Version int                        `json:"version"`
	Files   map[string]dailyFileTotals `json:"files"`
	dirty   bool
}

type dailyFileTotals struct {
	Modified int64                 `json:"modified"`
	Size     int64                 `json:"size"`
	Groups   []dailyAnalyticsGroup `json:"groups"`
}

type dailyAnalyticsKey struct {
	Category string `json:"category,omitempty"`
	PCID     string `json:"pc_id,omitempty"`
	PCName   string `json:"pc_name,omitempty"`
}

type dailyAnalyticsGroup struct {
	dailyAnalyticsKey
	Totals BillingAnalyticsCategory `json:"totals"`
}

type billingAnalyticsByDay map[string][]dailyAnalyticsGroup

func groupDailyAnalytics(rows []Session) []dailyAnalyticsGroup {
	indices := make(map[dailyAnalyticsKey]int)
	var groups []dailyAnalyticsGroup
	for _, row := range rows {
		if row.Status == "removed" {
			continue
		}
		key := dailyAnalyticsKey{Category: strings.TrimSpace(row.Category), PCID: row.PCID, PCName: row.PCName}
		i, exists := indices[key]
		if !exists {
			i = len(groups)
			indices[key] = i
			groups = append(groups, dailyAnalyticsGroup{dailyAnalyticsKey: key})
		}
		groups[i].Totals.addSession(row)
	}
	return groups
}

func (s *BillingStore) loadDailyTotalsLocked() *dailyTotalsCache {
	if s.dailyTotals != nil {
		return s.dailyTotals
	}
	cache := &dailyTotalsCache{}
	data, err := os.ReadFile(filepath.Join(s.path, "daily-totals.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		logf("billing", "could not read daily totals cache: %v", err)
	}
	if err != nil || json.Unmarshal(data, cache) != nil || cache.Version != dailyTotalsVersion || cache.Files == nil {
		cache = &dailyTotalsCache{Version: dailyTotalsVersion, Files: make(map[string]dailyFileTotals), dirty: true}
	}
	s.dailyTotals = cache
	return cache
}

func (s *BillingStore) saveDailyTotalsLocked() {
	cache := s.dailyTotals
	if !cache.dirty {
		return
	}
	err := func() error {
		file, err := os.CreateTemp(s.path, ".daily-totals-*")
		if err != nil {
			return err
		}
		defer os.Remove(file.Name())
		writeErr := json.NewEncoder(file).Encode(cache)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return err
		}
		return os.Rename(file.Name(), filepath.Join(s.path, "daily-totals.json"))
	}()
	if err != nil {
		logf("billing", "could not save daily totals cache: %v", err)
		return
	}
	cache.dirty = false
}

func (s *BillingStore) cachedDailyAnalytics(ranges ...billingDayRange) (billingAnalyticsByDay, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.require(); err != nil {
		return nil, err
	}
	return s.refreshDailyTotalsLocked(ranges)
}

func (s *BillingStore) refreshDailyTotalsLocked(ranges []billingDayRange) (billingAnalyticsByDay, error) {
	cache := s.loadDailyTotalsLocked()
	days := make(billingAnalyticsByDay)
	seen := make(map[string]bool)
	err := s.walkBillingDays(func(path, day string, entry os.DirEntry) error {
		key, err := filepath.Rel(s.path, path)
		if err != nil {
			return err
		}
		seen[key] = true
		if !billingDayInRanges(day, ranges) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		cached, exists := cache.Files[key]
		if !exists || cached.Modified != info.ModTime().UnixNano() || cached.Size != info.Size() {
			ledger := dailyLedger{}
			if err := ledger.readDay(path, day); err != nil {
				return err
			}
			cached = dailyFileTotals{info.ModTime().UnixNano(), info.Size(), groupDailyAnalytics(ledger.sessions)}
			cache.Files[key] = cached
			cache.dirty = true
		}
		days[day] = append(days[day], cached.Groups...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for key := range cache.Files {
		if !seen[key] {
			delete(cache.Files, key)
			cache.dirty = true
		}
	}
	s.saveDailyTotalsLocked()
	return days, nil
}

func (s *BillingStore) updateWrittenDailyTotalsLocked(ledger *dailyLedger) {
	cache := s.loadDailyTotalsLocked()
	for path := range ledger.changedPaths {
		if err := s.recordDailyTotalsLocked(path, billingSessionsForSource(path, ledger)); err != nil {
			logf("billing", "daily totals will refresh for %s on the next report: %v", path, err)
		}
	}
	if len(ledger.changedPaths) == 0 {
		// Legacy root-level writes can contain sessions from multiple days.
		for day := range ledger.changed {
			var rows []Session
			for _, row := range ledger.sessions {
				if date, err := billingDay(row); err == nil && date == day {
					rows = append(rows, row)
				}
			}
			if err := s.recordDailyTotalsLocked(filepath.Join(s.path, day+".csv"), rows); err != nil {
				logf("billing", "daily totals will refresh for %s on the next report: %v", day, err)
			}
		}
	}
	if cache.dirty {
		s.saveDailyTotalsLocked()
	}
}

func (s *BillingStore) recordDailyTotalsLocked(path string, rows []Session) error {
	key, err := filepath.Rel(s.path, path)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat CSV: %w", err)
	}
	cache := s.loadDailyTotalsLocked()
	cache.Files[key] = dailyFileTotals{info.ModTime().UnixNano(), info.Size(), groupDailyAnalytics(rows)}
	cache.dirty = true
	return nil
}

func (s *BillingStore) analyticsByDay(ranges []billingDayRange, customer string) (billingAnalyticsByDay, []string, []BillingAnalyticsPC, error) {
	totals := make(billingAnalyticsByDay)
	var candidates []Session
	if customer == "" {
		cached, err := s.cachedDailyAnalytics(ranges...)
		if err != nil {
			return nil, nil, nil, err
		}
		totals = cached
		for _, day := range slices.Sorted(maps.Keys(totals)) {
			for _, group := range totals[day] {
				candidates = append(candidates, Session{Category: group.Category, PCID: group.PCID, PCName: group.PCName})
			}
		}
	} else {
		rows, err := s.sessionsInBillingDays(ranges...)
		if err != nil {
			return nil, nil, nil, err
		}
		candidates = rows
		filtered := make(map[string][]Session)
		for _, row := range rows {
			if !billingAnalyticsMatches(row, "", "", customer) {
				continue
			}
			if day, err := billingDay(row); err == nil {
				filtered[day] = append(filtered[day], row)
			}
		}
		for day, rows := range filtered {
			totals[day] = groupDailyAnalytics(rows)
		}
	}
	categories, pcs := billingAnalyticsAvailableFilters(candidates)
	return totals, categories, pcs, nil
}

func (total *BillingAnalyticsCategory) addTotals(summary BillingAnalyticsCategory) {
	total.SessionCount += summary.SessionCount
	total.StandaloneSnackSales += summary.StandaloneSnackSales
	total.Minutes += summary.Minutes
	total.GameAmount += summary.GameAmount
	total.SnackAmount += summary.SnackAmount
	total.BilledAmount += summary.BilledAmount
	total.CollectedAmount += summary.CollectedAmount
	total.Outstanding += summary.Outstanding
}

func (totals billingAnalyticsByDay) report(start, end time.Time, category, pc string) (BillingAnalyticsSummary, []BillingAnalyticsDay, []BillingAnalyticsCategory) {
	var summary BillingAnalyticsSummary
	var days []BillingAnalyticsDay
	categories := make(map[string]BillingAnalyticsCategory)
	for date := start; date.Before(end); date = date.AddDate(0, 0, 1) {
		day := BillingAnalyticsDay{Date: date.Format(time.DateOnly)}
		for _, group := range totals[day.Date] {
			if !billingAnalyticsMatches(Session{Category: group.Category, PCID: group.PCID, PCName: group.PCName}, category, pc, "") {
				continue
			}
			name := group.Category
			if name == "" {
				name = "Uncategorized"
			}
			item := categories[name]
			item.Category = name
			item.addTotals(group.Totals)
			categories[name] = item
			day.SessionCount += group.Totals.SessionCount
			day.BilledAmount += group.Totals.BilledAmount
			day.GameAmount += group.Totals.GameAmount
			day.SnackAmount += group.Totals.SnackAmount
			day.CollectedAmount += group.Totals.CollectedAmount
			day.Outstanding += group.Totals.Outstanding
		}
		days = append(days, day)
		summary.SessionCount += day.SessionCount
		summary.BilledAmount += day.BilledAmount
		summary.GameAmount += day.GameAmount
		summary.SnackAmount += day.SnackAmount
		summary.CollectedAmount += day.CollectedAmount
		summary.Outstanding += day.Outstanding
	}
	out := slices.Collect(maps.Values(categories))
	sort.Slice(out, func(i, j int) bool { return out[i].Category < out[j].Category })
	return summary, days, out
}
