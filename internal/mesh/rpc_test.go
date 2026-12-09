package mesh

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/supavise/supavise/internal/mesh/peerapi"
)

// A caller can bound the answer of one call; other calls keep the limit of the peer API.
func TestRPCResponseLimit(t *testing.T) {
	h := newHarness(t, "n1", "n2")
	const size = 4096
	h.nodes["n2"].mgr.o.Mux.Handle("POST "+peerapi.PathLogs, func(w http.ResponseWriter, r *http.Request) {
		RespondJSON(w, http.StatusOK, peerapi.LogsResult{Present: []string{strings.Repeat("a", size)}})
	})
	h.start()
	m, path := h.nodes["n1"].mgr, peerapi.LogsPath("abcdefghijklmnopqrst")

	var out peerapi.LogsResult
	err := m.Call(WithResponseLimit(h.ctx, size), "n2", "POST", path, peerapi.LogsRequest{V: peerapi.LogsVersion}, &out)
	if err == nil || !strings.Contains(err.Error(), "more than 4096 bytes") || out.Present != nil {
		t.Fatalf("over the limit: %v, %d", err, len(out.Present))
	}
	for name, ctx := range map[string]context.Context{
		"under the limit": WithResponseLimit(h.ctx, 2*size),
		"no limit":        h.ctx,
		"zero":            WithResponseLimit(h.ctx, 0),
	} {
		out = peerapi.LogsResult{}
		if err := m.Call(ctx, "n2", "POST", path, peerapi.LogsRequest{V: peerapi.LogsVersion}, &out); err != nil || len(out.Present) != 1 || len(out.Present[0]) != size {
			t.Fatalf("%s: %v, %+v", name, err, len(out.Present))
		}
	}
	// The limit only lowers.
	for n, want := range map[int64]int64{-1: maxRPCBody, 0: maxRPCBody, 1: 1, maxRPCBody + 1: maxRPCBody} {
		if got := responseLimit(WithResponseLimit(context.Background(), n)); got != want {
			t.Errorf("limit %d reads %d, want %d", n, got, want)
		}
	}
}
