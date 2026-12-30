package hq

import (
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

func chiefAnswer(t *testing.T, status int, body string) Client {
	t.Helper()
	doer := doerFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	client, err := Open(doer, Identity{Origin: "https://hq.example", Key: "key", ProjectID: "p"})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// witness: internal/hq/chief_reads.go | if err := decoder.Decode(out); err != nil { → decoder.DisallowUnknownFields(); if err := decoder.Decode(out); err != nil {
func TestChiefRead_CRNewField_KeepsKnownValues(t *testing.T) {
	t.Parallel()
	projects := chiefAnswer(t, http.StatusOK, `{"rev":1,"projects":[
		{"id":"p","name":"one","status":"ACTIVE","tags":["dev"],"description":"extra"}]}`)
	gotProjects, err := projects.ListProjects(t.Context())
	wantProjects := []platform.Project{{ID: "p", Name: "one", Status: "ACTIVE", Tags: []string{"dev"}}}
	if err != nil || !reflect.DeepEqual(gotProjects, wantProjects) {
		t.Errorf("ListProjects returned %+v, %v, want %+v", gotProjects, err, wantProjects)
	}

	services := chiefAnswer(t, http.StatusOK, `{"rev":1,"services":[
		{"id":"s","projectId":"p","name":"api","status":"ACTIVE","type":"go@1","category":"USER","mode":"HA",
		 "ports":[{"port":8080,"protocol":"tcp","scheme":"http","portRouting":false,"httpRouting":true,"label":"web"},
		          {"port":9000,"protocol":"tcp","scheme":"tcp","portRouting":true,"httpRouting":false}]}]}`)
	gotServices, err := services.ListServices(t.Context(), "")
	wantServices := []platform.ServiceStack{{
		ID: "s", ProjectID: "p", Name: "api", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "go@1", ServiceStackTypeCategoryName: "USER"},
		Ports: []platform.Port{
			{Port: 8080, Protocol: "tcp", Scheme: "http", Public: true, HTTPSupport: true},
			{Port: 9000, Protocol: "tcp", Scheme: "tcp", Public: true},
		},
	}}
	if err != nil || !reflect.DeepEqual(gotServices, wantServices) {
		t.Errorf("ListServices returned %+v, %v, want %+v", gotServices, err, wantServices)
	}
}

// witness: internal/hq/chief_reads.go | if s.ID == "" || s.ProjectID == "" || s.Ports == nil { → if s.ID == "" || s.Ports == nil {
func TestChiefRead_CRLists_RequiresOneCompleteList(t *testing.T) {
	t.Parallel()
	projects, err := chiefAnswer(t, http.StatusOK, `{"projects":[]}`).ListProjects(t.Context())
	if err != nil || projects == nil || len(projects) != 0 {
		t.Errorf("ListProjects returned %#v, %v, want an empty list", projects, err)
	}
	services, err := chiefAnswer(t, http.StatusOK, `{"services":[]}`).ListServices(t.Context(), "")
	if err != nil || services == nil || len(services) != 0 {
		t.Errorf("ListServices returned %#v, %v, want an empty list", services, err)
	}

	for _, body := range []string{
		`{}`,
		`{"projects":null}`,
		`{"projects":[{"id":"p"},{}]}`,
		`{"projects":[{"id":"p","tags":1}]}`,
		`{"projects":[]} {}`,
	} {
		got, err := chiefAnswer(t, http.StatusOK, body).ListProjects(t.Context())
		if err == nil || got != nil {
			t.Errorf("ListProjects returned %+v, %v for %s, want an error and no projects", got, err, body)
		}
	}
	for _, body := range []string{
		`{}`,
		`{"services":null}`,
		`{"services":[{"projectId":"p","ports":[]}]}`,
		`{"services":[{"id":"s","ports":[]}]}`,
		`{"services":[{"id":"s","projectId":"p","ports":[]},{"id":"t","projectId":"q"}]}`,
		`{"services":[{"id":"s","projectId":"p","ports":null}]}`,
		`{"services":[{"id":"s","projectId":"p","ports":[{"port":"80"}]}]}`,
		`{"services":[]} x`,
	} {
		got, err := chiefAnswer(t, http.StatusOK, body).ListServices(t.Context(), "p")
		if err == nil || got != nil {
			t.Errorf("ListServices returned %+v, %v for %s, want an error and no services", got, err, body)
		}
	}
}

// witness: internal/hq/chief_reads.go | projectID != "" && s.ProjectID != projectID → projectID != "" && s.ProjectID == projectID
func TestChiefRead_CRFilter_OnlyTheRequestedProject(t *testing.T) {
	t.Parallel()
	client := chiefAnswer(t, http.StatusOK, `{"services":[
		{"id":"a","projectId":"p","ports":[]},{"id":"b","projectId":"q","ports":[]}]}`)
	got, err := client.ListServices(t.Context(), "q")
	if err != nil || len(got) != 1 || got[0].ID != "b" || got[0].ProjectID != "q" {
		t.Errorf("ListServices returned %+v, %v, want only service b in q", got, err)
	}
}

// witness: internal/hq/chief_reads.go | return chiefRefusal(err) → return err
func TestChiefRead_CRRefusal_KeepsThePermissionReason(t *testing.T) {
	t.Parallel()
	client := chiefAnswer(t, http.StatusForbidden, `{"code":"forbidden","reason":"not_chief"}`)
	got, err := client.ListProjects(t.Context())
	var denied *platform.PlatformError
	var refused *RefusedError
	if got != nil || !errors.As(err, &denied) || denied.Code != platform.ErrPermissionDenied ||
		!errors.As(err, &refused) || refused.Status != http.StatusForbidden || refused.Reason != "not_chief" {
		t.Errorf("ListProjects returned %+v, %v, want permission denied with forbidden/not_chief", got, err)
	}
}
