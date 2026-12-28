// Package domain holds Today's pure rules: ranking and snooze reconciliation.
package domain

import (
	"cmp"
	"slices"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
)

// Rank sorts in place: band, then due time (none last), then the kind's rank, then the key, so
// the order is stable.
func Rank(items []attention.Item) {
	slices.SortStableFunc(items, func(a, b attention.Item) int {
		if c := cmp.Compare(a.Band, b.Band); c != 0 {
			return c
		}
		switch {
		case a.Due == nil && b.Due != nil:
			return 1
		case a.Due != nil && b.Due == nil:
			return -1
		case a.Due != nil && b.Due != nil:
			if c := cmp.Compare(*a.Due, *b.Due); c != 0 {
				return c
			}
		}
		if c := cmp.Compare(a.Rank, b.Rank); c != 0 {
			return c
		}
		return strings.Compare(a.Key, b.Key)
	})
}

// ModuleOf is the module that issued a key.
func ModuleOf(key string) string {
	module, _, _ := strings.Cut(key, ":")
	return module
}

// Reconcile partitions the current items by their snoozes (key to the evidence it was snoozed at)
// and returns the snoozes that have ended: the source answered and the problem is gone, or its
// evidence changed. A source that did not answer never ends a snooze. Both partitions are ranked.
func Reconcile(items []attention.Item, snoozes map[string]string, answered map[string]bool) (shown, hidden []attention.Item, ended []string) {
	current := make(map[string]string, len(items))
	for _, i := range items {
		current[i.Key] = i.Evidence
	}
	for key, evidence := range snoozes {
		now, present := current[key]
		if answered[ModuleOf(key)] && (!present || now != evidence) {
			ended = append(ended, key)
		}
	}
	slices.Sort(ended)
	for _, i := range items {
		if ev, ok := snoozes[i.Key]; ok && ev == i.Evidence {
			hidden = append(hidden, i)
		} else {
			shown = append(shown, i)
		}
	}
	Rank(shown)
	Rank(hidden)
	return shown, hidden, ended
}
