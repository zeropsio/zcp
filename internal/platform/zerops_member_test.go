package platform_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/testhttp"
)

// MN-MEMBER: the name is that of the member asked for, in the client's org.
// witness: internal/platform/zerops.go | if member.UserId.TypedString().String() == userID { → if true {
func TestMemberName_MNMember_TheMemberAskedFor(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/user/info") {
			fmt.Fprint(w, `{"id":"key","email":"a@b.com","fullName":"ZCP","clientUserList":[{"id":"cu","clientId":"org-a","userId":"key"}]}`)
			return
		}
		var asked struct {
			Search []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"search"`
		}
		_ = json.NewDecoder(r.Body).Decode(&asked)
		org := ""
		for _, term := range asked.Search {
			if term.Name == "clientId" {
				org = term.Value
			}
		}
		if org != "org-a" {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"code":"invalidUserInput","message":"clientId: not defined"}}`)
			return
		}
		fmt.Fprint(w, `{"items":[{"id":"cu-1","clientId":"org-a","userId":"u-1","status":"ACTIVE","user":{"id":"u-1","fullName":"Someone Else"}},{"id":"cu-2","clientId":"org-a","userId":"u-2","status":"ACTIVE","user":{"id":"u-2","fullName":"Ellis"}}]}`)
	}))
	t.Cleanup(srv.Close)
	client := platform.NewZeropsClientOn("token", srv.URL, testhttp.Client(srv))
	for id, want := range map[string]string{"u-2": "Ellis", "u-9": ""} {
		if got, err := client.MemberName(t.Context(), id); err != nil || got != want {
			t.Errorf("MemberName(%s) = %q, %v; want %q", id, got, err, want)
		}
	}
}
