// Tests for: ops/services_once.go — one read of the project's services per call.
package ops

import (
	"errors"
	"sync"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/services_once.go | c.read[projectID] = services → _ = c.read
func TestServicesOnce_DISvcOnce_StepsShareOneReadAndAFailureIsNotKept(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "app"}})
	mock.WithError("ListServicesDirect", errors.New("no answer"))
	client := ServicesOnce(mock)
	if _, err := client.ListServicesDirect(t.Context(), "proj-1"); err == nil {
		t.Fatal("a failed read answered as a list")
	}
	mock.WithError("ListServicesDirect", nil)

	var steps sync.WaitGroup
	for range 4 {
		steps.Go(func() {
			services, err := client.ListServicesDirect(t.Context(), "proj-1")
			if err != nil || len(services) != 1 || services[0].Name != "app" {
				t.Errorf("list = %+v, %v; want app", services, err)
				return
			}
			services[0].Name = "" // a step's own copy
		})
	}
	steps.Wait()
	if n := mock.CallCount("ListServicesDirect"); n != 2 {
		t.Errorf("the project's services were read %d times, want the failed read and one more", n)
	}
}
