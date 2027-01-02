package sdag

import (
	"reflect"
	"sync"
	"testing"
)

func TestModelCatalogFromMap(t *testing.T) {
	cat := NewModelCatalogFromMap(map[string][]string{
		"kimi":   {"k3.2-flash", "kimi:k3.2-flash", " kimi-k2 ", ""},
		"openai": {"gpt-5", "custom:already"},
	})
	for _, alias := range []string{"kimi:k3.2-flash", "kimi:kimi-k2", "openai:gpt-5", "custom:already"} {
		if !cat.Has(alias) {
			t.Errorf("expected Has(%q) true", alias)
		}
	}
	for _, alias := range []string{"kimi:kimi:k3.2-flash", "k3.2-flash", "KIMI:K3.2-FLASH", "kimi:"} {
		if cat.Has(alias) {
			t.Errorf("expected Has(%q) false", alias)
		}
	}
	want := []string{"custom:already", "kimi:k3.2-flash", "kimi:kimi-k2", "openai:gpt-5"}
	if got := cat.List(); !reflect.DeepEqual(got, want) {
		t.Fatalf("List() = %v, want %v", got, want)
	}
	// Returned slice must be a copy: mutating it must not affect future List().
	l := cat.List()
	l[0] = "mutated"
	if cat.List()[0] != want[0] {
		t.Fatalf("List() leaked internal slice")
	}
}

func TestModelCatalogConcurrentReads(t *testing.T) {
	cat := NewModelCatalogFromMap(map[string][]string{"p": {"m1", "m2"}})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = cat.Has("p:m1")
				_ = cat.List()
			}
		}()
	}
	wg.Wait()
}
