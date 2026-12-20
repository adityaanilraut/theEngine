package tools

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestDiscoveryPaginationAndSchemaSize(t *testing.T) {
	small := []*Tool{{Name: "mcp__demo__small", Description: "Small"}}
	if got := WithDiscovery(small); len(got) != 1 || got[0].Deferred() {
		t.Fatal("small catalog deferred")
	}
	large := []*Tool{{Name: "mcp__demo__large", Description: strings.Repeat("x", 41<<10)}}
	if got := WithDiscovery(large); len(got) != 2 || !got[1].Deferred() {
		t.Fatal("large schema sent up front")
	}
	var catalog []*Tool
	for i := range 11 {
		catalog = append(catalog, &Tool{Name: fmt.Sprintf("mcp__demo__item%d", i)})
	}
	list := WithDiscovery(catalog)
	search := list[0]
	out, err := search.Run(t.Context(), json.RawMessage(`{"query":"*","offset":5}`))
	if err != nil || !strings.Contains(out, "offset 10") {
		t.Fatalf("page %q: %v", out, err)
	}
	for i, tool := range list[1:] {
		if tool.Deferred() != (i < 5 || i >= 10) || catalog[i].Deferred() {
			t.Errorf("wrong visibility for %s", tool.Name)
		}
	}
	if _, err := search.Run(t.Context(), json.RawMessage(`{"query":"item","offset":-1}`)); err == nil {
		t.Fatal("negative offset accepted")
	}
}
