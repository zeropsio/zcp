package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/mate"
)

// witness: cmd/zcp/mate.go | body, err := json.Marshal(capabilitiesAnswer{Contract: mate.SupportedContract, Capabilities: mateCapabilities()}) → body, err := json.Marshal(capabilitiesAnswer{Contract: mate.SupportedContract, Capabilities: mateCapabilities()[1:]})
func TestCapabilities_CapOne_SameListAsStatus(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var out bytes.Buffer
	if code := runCapabilitiesCmd([]string{"--json"}, &out); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var got capabilitiesAnswer
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("%q: %v", out.String(), err)
	}
	status := readMateStatus("9.0.0", true)
	if got.Contract != mate.SupportedContract || !slices.Equal(got.Capabilities, status.Capabilities) {
		t.Fatalf("capabilities %+v, want contract %d and %v", got, mate.SupportedContract, status.Capabilities)
	}
}

// witness: cmd/zcp/mate.go | mateCapabilityChangeNewParts), mateCapabilityServingAsk, mateCapabilityOriginAnswered) → mateCapabilityChangeNewParts), mateCapabilityOriginAnswered)
func TestCapabilities_CapServingAsk_ListsTheAskLineReader(t *testing.T) {
	t.Parallel()
	if !slices.Contains(mateCapabilities(), "serving-ask") {
		t.Fatalf("capabilities %v lack serving-ask", mateCapabilities())
	}
}
