package registry

import "testing"

func TestForkModelsFillCatalogGapsWithoutOverridingUpstream(t *testing.T) {
	original := getModels()
	t.Cleanup(func() {
		modelsCatalogStore.mu.Lock()
		modelsCatalogStore.data = original
		modelsCatalogStore.mu.Unlock()
	})

	if _, err := publishCatalogBytes([]byte(`{"claude":[{"id":"claude-opus-5-5"}]}`)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"claude-opus-5-5", "claude-opus-5-6", "claude-sonnet-5-6"} {
		if LookupStaticModelInfo(id) == nil {
			t.Errorf("%s is not routable after publishing a catalog without it", id)
		}
	}
	if info := LookupStaticModelInfo("claude-sonnet-5-6"); info != nil && (info.Thinking == nil || info.Thinking.ZeroAllowed) {
		t.Errorf("claude-sonnet-5-6 thinking = %+v, want adaptive-only", info.Thinking)
	}

	if _, err := publishCatalogBytes([]byte(`{"claude":[{"id":"claude-opus-5-6","display_name":"Upstream Opus 5.6"}]}`)); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, model := range GetClaudeModels() {
		if model.ID == "claude-opus-5-6" {
			count++
			if model.DisplayName != "Upstream Opus 5.6" {
				t.Errorf("display name = %q, want the upstream entry", model.DisplayName)
			}
		}
	}
	if count != 1 {
		t.Errorf("claude-opus-5-6 appears %d times, want 1", count)
	}
}
