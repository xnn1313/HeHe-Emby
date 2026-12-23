package library

// Batch 9: per-field metadata locks. Scraping must not overwrite a
// locked field; manual editing locks changed fields when enabled.
// Storage-agnostic: callers persist LockSet as JSON per item.

import (
	"encoding/json"
	"fmt"
	"sort"
)

// LockableFields is the closed enum of lockable metadata fields.
var LockableFields = []string{
	"name", "originalName", "overview", "tagline", "genres", "studios",
	"people", "providerIds", "premiereDate", "endDate", "communityRating",
	"officialRating", "runtime", "productionYear", "tags", "primaryImage",
	"backdrop", "logo",
}

var lockable = func() map[string]bool {
	m := map[string]bool{}
	for _, f := range LockableFields {
		m[f] = true
	}
	return m
}()

// LockSet is one item's locked fields.
type LockSet map[string]bool

// ParseLockSet decodes stored JSON (empty = no locks).
func ParseLockSet(raw string) (LockSet, error) {
	if raw == "" {
		return LockSet{}, nil
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, err
	}
	out := LockSet{}
	for _, f := range list {
		if !lockable[f] {
			return nil, fmt.Errorf("unknown lockable field %q", f)
		}
		out[f] = true
	}
	return out, nil
}

// Marshal renders the set as a sorted JSON array for storage.
func (s LockSet) Marshal() string {
	list := s.List()
	b, _ := json.Marshal(list)
	return string(b)
}

// List returns locked field names sorted.
func (s LockSet) List() []string {
	out := []string{}
	for f, on := range s {
		if on {
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out
}

// Set locks or unlocks one field; unknown fields are rejected.
func (s LockSet) Set(field string, locked bool) error {
	if !lockable[field] {
		return fmt.Errorf("unknown lockable field %q", field)
	}
	if locked {
		s[field] = true
	} else {
		delete(s, field)
	}
	return nil
}

// IsLocked reports whether scraping must skip the field.
func (s LockSet) IsLocked(field string) bool { return s[field] }

// FilterScraped drops locked fields from a scraped update map,
// returning the fields actually applied and those skipped.
func (s LockSet) FilterScraped(update map[string]any) (applied, skipped []string) {
	for f := range update {
		if s[f] {
			skipped = append(skipped, f)
			delete(update, f)
		} else {
			applied = append(applied, f)
		}
	}
	sort.Strings(applied)
	sort.Strings(skipped)
	return applied, skipped
}

// LockChanged locks fields whose value differs between before/after
// (manual-edit auto-lock). Returns newly locked fields.
func (s LockSet) LockChanged(before, after map[string]any) []string {
	var newly []string
	for f, v := range after {
		if !lockable[f] || s[f] {
			continue
		}
		b, _ := json.Marshal(before[f])
		a, _ := json.Marshal(v)
		if string(b) != string(a) {
			s[f] = true
			newly = append(newly, f)
		}
	}
	sort.Strings(newly)
	return newly
}
