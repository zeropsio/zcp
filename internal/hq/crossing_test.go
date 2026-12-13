package hq

import (
	"context"
	"net/http"
	"testing"
)

// witness: internal/hq/crossing.go | 		Cross bool `json:"cross"` → 		Cross bool `json:"-"`
func TestClient_MayCross_ReadsTheSwitch(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]bool{`{"cross":true}`: true, `{"cross":false}`: false, `{}`: false} {
		client, calls := answering(t, body)
		got, err := client.MayCross(context.Background())
		if err != nil || got != want {
			t.Fatalf("%s: cross = %v, error = %v; want %v", body, got, err, want)
		}
		if len(*calls) != 1 || (*calls)[0].Path != "/api/mate/crossing" || (*calls)[0].Method != http.MethodGet {
			t.Fatalf("calls = %+v, want one GET of the crossing switch", *calls)
		}
	}
}
