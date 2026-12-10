//go:build windows

package main

import "testing"

func TestFaroCollectorURL(t *testing.T) {
	for _, test := range []struct {
		url   string
		valid bool
	}{
		{"https://faro-collector-test.grafana.net/collect/abc123", true},
		{"https://faro-collector-test.grafana.net.invalid/collect/abc123", false},
		{"http://faro-collector-test.grafana.net/collect/abc123", false},
		{"https://faro-collector-test.grafana.net/collect/abc123?secret=value", false},
		{"https://user@faro-collector-test.grafana.net/collect/abc123", false},
	} {
		if got := validFaroCollector(test.url); got != test.valid {
			t.Errorf("%q validity: %v", test.url, got)
		}
	}
}
