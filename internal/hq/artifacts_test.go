package hq

import (
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

type doerFunc func(*http.Request) (*http.Response, error)

func (f doerFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

// witness: internal/hq/artifacts.go | part, err := form.CreateFormFile("file", file.Path) → part, err := form.CreateFormFile("file", file.Path[len(file.Path)-9:])
func TestPublishArtifact_HFPaths_FilesGoOnceAtTheirWholePaths(t *testing.T) {
	t.Parallel()
	calls, status := 0, http.StatusCreated
	var sent []string
	client := Client{call: hqClient{address: "https://hq.example", http: doerFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			t.Fatal(err)
		}
		sent = []string{r.Method + " " + r.URL.Path}
		for form := multipart.NewReader(r.Body, params["boundary"]); ; {
			part, err := form.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(part)
			_, disposition, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
			sent = append(sent, disposition["name"]+" "+disposition["filename"]+"="+string(body))
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(
			`{"artifact":{"id":"a1","url":"https://a.example/a/a1","title":"Report","createdAt":"2026-12-23T10:00:00Z","expiresAt":"2027-03-23T10:00:00Z","mateProjectId":"p","createdBy":null}}`))}, nil
	})}}.Once()
	files := []ArtifactFile{{Path: "index.html", Bytes: []byte("page")}, {Path: "img/chart.png", Bytes: []byte("chart")}}
	made, err := client.PublishArtifact(t.Context(), ArtifactUpload{Title: "Report", Files: files})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"POST /api/mate/artifacts", "title =Report", "file index.html=page", "file img/chart.png=chart"}; !reflect.DeepEqual(sent, want) {
		t.Errorf("sent %q, want %q", sent, want)
	}
	if made.URL != "https://a.example/a/a1" || made.ExpiresAt.Year() != 2027 {
		t.Errorf("answered %+v", made)
	}
	calls, status = 0, http.StatusServiceUnavailable
	if _, err := client.PublishArtifact(t.Context(), ArtifactUpload{Title: "Report", Files: files}); !IsUnavailable(err) || calls != 1 {
		t.Errorf("503: %v after %d calls, want unavailable after 1", err, calls)
	}
}

// witness: internal/hq/artifacts.go | if field[1] == "" { → if field[1] == "" && method != http.MethodPut {
func TestUpdateArtifact_HFUpdate_AnExtensionCarriesNeitherFilesNorTitle(t *testing.T) {
	t.Parallel()
	var sent string
	client := Client{call: hqClient{address: "https://hq.example", http: doerFunc(func(r *http.Request) (*http.Response, error) {
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			t.Fatal(err)
		}
		sent = r.Method + " " + r.URL.Path
		if part, err := multipart.NewReader(r.Body, params["boundary"]).NextPart(); err == nil {
			sent += " with " + part.FormName()
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(
			`{"artifact":{"id":"a1","url":"https://a.example/a/a1","title":"Report","expiresAt":"2027-03-23T10:00:00Z"}}`))}, nil
	})}}
	if _, err := client.UpdateArtifact(t.Context(), "a1", ArtifactUpload{}); err != nil {
		t.Fatal(err)
	}
	if want := "PUT /api/mate/artifacts/a1"; sent != want {
		t.Errorf("sent %q, want %q", sent, want)
	}
}
