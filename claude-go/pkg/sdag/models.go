package sdag

import (
	"sort"
	"strings"
	"sync"
)

// ModelCatalogSet is a thread-safe immutable ModelCatalog built from provider
// model lists.
type ModelCatalogSet struct {
	mu      sync.RWMutex
	aliases map[string]struct{}
	list    []string
}

// NewModelCatalogFromMap builds a ModelCatalog containing "provider:model"
// aliases. Values that already contain ":" are treated as full aliases and
// included verbatim (never double-prefixed).
func NewModelCatalogFromMap(providers map[string][]string) ModelCatalog {
	set := make(map[string]struct{}, len(providers)*4)
	for provider, models := range providers {
		provider = strings.TrimSpace(provider)
		for _, m := range models {
			m = strings.TrimSpace(m)
			if m == "" {
				continue
			}
			if strings.Contains(m, ":") {
				set[m] = struct{}{}
				continue
			}
			if provider != "" {
				set[provider+":"+m] = struct{}{}
			}
		}
	}
	list := make([]string, 0, len(set))
	for k := range set {
		list = append(list, k)
	}
	sort.Strings(list)
	return &ModelCatalogSet{aliases: set, list: list}
}

func (c *ModelCatalogSet) Has(alias string) bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.aliases[alias]
	return ok
}

func (c *ModelCatalogSet) List() []string {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]string, len(c.list))
	copy(out, c.list)
	return out
}
