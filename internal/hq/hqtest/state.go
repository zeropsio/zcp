package hqtest

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
)

// StateHQ is an HQ that answers {"mate": mate} to the Mate's state read,
// projected to its requested parts (GET /api/mate/state?parts=...), or 503
// when mate is "", and hands every other request to next, or answers it 404
// when next is nil.
func StateHQ(mate string, next hq.Doer) hq.Doer { return stateHQ{mate: mate, next: next} }

type stateHQ struct {
	mate string
	next hq.Doer
}

func (s stateHQ) Do(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet && req.URL.Path == "/api/mate/state" {
		if s.mate == "" {
			return answer(http.StatusServiceUnavailable, `{"code":"unavailable"}`), nil
		}
		return answer(http.StatusOK, `{"mate":`+matePartsAnswer(s.mate, req.URL.Query().Get("parts"))+`}`), nil
	}
	if s.next != nil {
		return s.next.Do(req)
	}
	return answer(http.StatusNotFound, `{"code":"not_found"}`), nil
}

// StateRoute is handler with the Mate's state read answered {"mate": mate},
// or 503 when mate is "", for a test's HQ server.
func StateRoute(mate string, handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/mate/state" {
			w.Header().Set("Content-Type", "application/json")
			if mate == "" {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"code":"unavailable"}`)
				return
			}
			_, _ = io.WriteString(w, `{"mate":`+matePartsAnswer(mate, r.URL.Query().Get("parts"))+`}`)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

func matePartsAnswer(mate, requested string) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(mate), &fields) != nil || fields == nil {
		return mate
	}
	asked := make(map[string]bool)
	for part := range strings.SplitSeq(requested, ",") {
		asked[part] = true
	}
	partFields := map[string][]string{
		"app":               {"appName", "openPerBranch", "mergeLimited", "mates", "production", "hasStage", "stage"},
		"repos":             {"repos"},
		"changes":           {"changes"},
		"previewBuilds":     {"previewBuilds"},
		"inventoryBranches": {"inventoryBranches"},
		"problems":          {"problems"},
		"chief":             {"chief"},
		"startCandidates":   {"startCandidates", "newWorkStart", "newDraft"},
	}
	for part, names := range partFields {
		if asked[part] {
			continue
		}
		for _, name := range names {
			delete(fields, name)
		}
	}
	if !asked["chief"] && !asked["startCandidates"] {
		delete(fields, "ownerUserId")
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return mate
	}
	return string(raw)
}

func answer(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}
