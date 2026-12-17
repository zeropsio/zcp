//go:build api

package schema

import (
	"context"
	"strings"
	"testing"
	"time"
)

// witness: internal/schema/validate_jsonschema.go | if err := v.compiled.Validate(doc); err != nil { → if err := v.compiled.Validate(map[string]any{"services": 1}); err != nil {
func TestImportValidator_PublishedPRG1Schema_ValidatesTheNestedShape(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	validator, err := NewCache(time.Hour, "", nil).ImportValidator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if errs := validator.Validate(kioskImportYAML); len(errs) != 0 {
		t.Fatalf("published schema rejected the nested shape: %+v", errs)
	}
	errs := validator.Validate("services:\n  - hostname: kiosk\n    type: ubuntu/nodejs@24\n    minCpu: 1\n")
	if len(errs) == 0 {
		t.Fatal("published schema accepted flat minCpu")
	}
	if errs[0].Service != "kiosk" || !strings.Contains(errs[0].Correction, "verticalAutoscaling.minCpu") {
		t.Fatalf("published schema finding lacks recovery: %+v", errs)
	}
	t.Logf("published import schema: %s sha256=%s", validator.SourceURL, validator.Digest)
}
