package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// keptSwitchOn is zcp's own switch-on of a subdomain among the kept calls. Its
// steps are the service's hostname, and its process is named once Zerops took
// the request.
const keptSwitchOn = "switch-on"

// switchOnFinisher goes on with a switch-on whose zcp ended before it read the
// record again: it stamps one that opened the subdomain, and switches one off
// again that a person closed meanwhile. A failed step leaves the record, else
// the next look would take the subdomain for one a person opened.
func switchOnFinisher(client platform.Client, projectID, stateDir string) Finisher {
	return func(ctx context.Context, kept *keptCall) *mcp.CallToolResult {
		var hostname string
		if err := kept.steps(&hostname); err != nil {
			return convertError(err)
		}
		opened, reopened, err := switchOnEnd(ctx, client, projectID, hostname, kept.record.ProcessIDs)
		if err != nil {
			kept.again = true
			return convertError(fmt.Errorf("read how the switch-on of the subdomain of %s ended: %w", hostname, err))
		}
		var closed bool
		if reopened {
			_, err = recordSwitchedOn(stateDir, hostname, opened)
		} else {
			_, closed, err = settleSwitchedOn(ctx, client, projectID, stateDir, hostname, opened)
		}
		if err != nil {
			kept.again = true
			return convertError(err)
		}
		if closed {
			return textResult(fmt.Sprintf("The subdomain of %s was closed while zcp switched it on, so zcp switched it off again.", hostname))
		}
		return textResult(fmt.Sprintf("The switch-on of the subdomain of %s ended and is recorded.", hostname))
	}
}

// switchOnEnd waits for the end of a kept switch-on. opened is whether it
// opened the subdomain: by its process, or by the service for one whose zcp
// ended before it knew the process. reopened is a newer switch-on by another.
func switchOnEnd(ctx context.Context, client platform.Client, projectID, hostname string, processIDs []string) (opened, reopened bool, err error) {
	svc, err := ops.LookupService(ctx, client, projectID, hostname)
	if err != nil {
		return false, false, err
	}
	asked, newest, err := ops.AskedSubdomain(ctx, client, projectID, svc.ID)
	if err != nil {
		return false, false, err
	}
	if len(processIDs) > 0 {
		reopened = asked == topology.SubdomainOn && newest != processIDs[0]
		process, err := ops.FollowProcess(ctx, client, processIDs[0], nil)
		return err == nil && ops.ProcessOutcomeOf(process.Status) == ops.ProcessFinished, reopened, nil
	}
	if asked == topology.SubdomainOn {
		if _, err := ops.FollowProcess(ctx, client, newest, nil); err != nil {
			return false, false, err
		}
	}
	svc, err = client.GetService(ctx, svc.ID)
	if err != nil {
		return false, false, err
	}
	return svc.SubdomainAccess, false, nil
}

// switchOnKept reports a switch-on of hostname's subdomain by zcp that is not
// settled yet: a subdomain read on is then zcp's, not one a person opened.
func switchOnKept(stateDir, hostname string) bool {
	dir := filepath.Join(stateDir, keptCallsDir)
	records, err := os.ReadDir(dir)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	for _, f := range records {
		if !strings.HasPrefix(f.Name(), keptSwitchOn+"-") || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			continue // settled meanwhile
		}
		var record keptRecord
		var of string
		if json.Unmarshal(raw, &record) == nil && json.Unmarshal(record.Steps, &of) == nil && of == hostname {
			return true
		}
	}
	return false
}
