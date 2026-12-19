package tools

import (
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// HC-SELFSHADOW: a hand-over whose zerops.yaml declares a key as a reference
// to itself is refused, naming each key with its setups; another key hands over.
// witness: internal/tools/hq_change_description.go | if len(shadows) == 0 { → if len(shadows) >= 0 {
func TestHandover_HCSelfShadow_ASameKeyLineIsRefusedBeforeHQHearsIt(t *testing.T) {
	t.Parallel()
	shadowed := `zerops:
  - setup: app
    run:
      envVariables:
        PORT: "3000"
        ADMIN_PASSWORD: ${ADMIN_PASSWORD}
  - setup: api
    run:
      envVariables:
        DATABASE_URL: ${db_connectionString}
        ADMIN_PASSWORD: ${ADMIN_PASSWORD}
  - setup: apppool
    run:
      start: zcp-devsup run
`
	err := handoverShadowRefusal("zerops.yaml", shadowed)
	var pe *platform.PlatformError
	if !errors.As(err, &pe) || pe.Code != platform.ErrInvalidZeropsYml {
		t.Fatalf("want an INVALID_ZEROPS_YML refusal, got %v", err)
	}
	if !strings.Contains(pe.Message, "ADMIN_PASSWORD (setup app, api)") {
		t.Errorf("refusal names no key with its setups: %s", pe.Message)
	}
	if !strings.Contains(pe.Suggestion, "APP_KEY: ${APP_KEY_SECRET}") || !strings.Contains(pe.Suggestion, "hand over again") {
		t.Errorf("refusal says no shape to write instead: %s", pe.Suggestion)
	}
	renamed := strings.ReplaceAll(shadowed, "ADMIN_PASSWORD: ${ADMIN_PASSWORD}", "ADMIN_PASSWORD: ${WAITLIST_ADMIN_PASSWORD}")
	if err := handoverShadowRefusal("zerops.yaml", renamed); err != nil {
		t.Errorf("a value under another key must hand over: %v", err)
	}
}
