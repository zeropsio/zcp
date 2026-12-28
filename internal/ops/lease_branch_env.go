package ops

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// A pool container runs the run.envVariables of the version it was created
// from, and only main's setup reaches a pool (DP-45). What the checkout's own
// zerops.yaml sets otherwise reaches the copy alone: its dev servers through
// the overlay, its commands through `zcp run` (LeaseEnv; docs/spec-workflows.md §8 DP-46).

// leaseValues are a lease's own values (overlayReads.leaseValues).
type leaseValues struct {
	all map[string]string
	// branch names the values the checkout's pool setup sets otherwise than
	// the version the container was created from.
	branch map[string]bool
	// resolve is a branch value with every reference left in it resolved, or
	// why it cannot be.
	resolve func(value string) (resolved, why string)
	// nodeOptions is the NODE_OPTIONS that gives the lease's dev servers the
	// heap of the pool's RAM (NodeHeap.options), "" to set none.
	nodeOptions string
}

// addBranchValues marks in values the run.envVariables of setup in body, the
// checkout's zerops.yaml, that differ from those the lease's container
// deployed. A pool with no deploy has none.
// rows are the pool's own variables that are no secret, poolOwn the names of all.
func (o overlayReads) addBranchValues(ctx context.Context, lease LeaseTargetInfo, body, setup string, rows map[string]string, poolOwn map[string]bool, values *leaseValues) error {
	own, found, err := setupRunVariables(body, setup)
	if err != nil {
		return err
	}
	if !found || len(own) == 0 || o.client == nil || lease.PoolServiceID == "" {
		return nil
	}
	version := lease.AppVersionID
	if version == "" {
		pool, err := o.client.GetService(ctx, lease.PoolServiceID)
		if err != nil {
			return fmt.Errorf("read pool %s: %w", lease.Pool, err)
		}
		if pool.ActiveAppVersion == nil {
			return nil
		}
		version = pool.ActiveAppVersion.ID
	}
	deployed, err := versionVariables(ctx, o.client, version)
	if err != nil {
		return fmt.Errorf("read the variables pool %s deployed: %w", lease.Pool, err)
	}
	ours, theirs := expandedOver(rows, own), expandedOver(rows, deployed)
	for name := range own {
		value := ours[name]
		if have, ok := theirs[name]; ok && have == value {
			continue
		}
		if values.branch == nil {
			values.branch = map[string]bool{}
		}
		values.branch[name] = true
		values.all[name] = value
	}
	if len(values.branch) == 0 {
		return nil
	}
	services, err := o.client.ListServicesDirect(ctx, o.projectID)
	if err != nil {
		return fmt.Errorf("read the project's services: %w", err)
	}
	shared, err := o.client.GetProjectEnv(ctx, o.projectID)
	if err != nil {
		return fmt.Errorf("read the project's Shared values: %w", err)
	}
	r := branchResolver{
		scope:  ServiceEnvScope{Hostname: lease.Pool, Entries: own, Own: poolOwn},
		types:  map[string]string{},
		shared: map[string]string{},
		env:    o.env,
	}
	if r.env == nil {
		r.env = LiveContainerEnv
	}
	r.project = ProjectEnvScope{Shared: map[string]bool{}, Hosts: NewEnvRefClassifier(services)}
	for _, svc := range services {
		r.types[svc.Name] = svc.ServiceStackTypeInfo.ServiceStackTypeVersionName
	}
	for _, row := range shared {
		r.project.Shared[row.Key] = true
		if row.Content != platform.MaskedEnvValue {
			r.shared[row.Key] = row.Content
		}
	}
	values.resolve = r.resolve
	return nil
}

// expandedOver is rows, a pool's own variables, under list, a setup's, which
// beats them by name, each with its references to the others replaced.
func expandedOver(rows, list map[string]string) map[string]string {
	own := maps.Clone(rows)
	if own == nil {
		own = map[string]string{}
	}
	maps.Copy(own, list)
	out := make(map[string]string, len(own))
	for name, value := range own {
		out[name] = expandOwnRefs(value, own)
	}
	return out
}

// expandOwnRefs is value with each reference to another of own replaced by it.
// A cycle leaves its references.
func expandOwnRefs(value string, own map[string]string) string {
	for range maxRefExpansionDepth {
		expanded := replaceRefs(value, func(ref topology.EnvRef) (string, bool) {
			held, ok := own[ref.Name]
			if ok && len(ref.Modifiers) > 0 && len(topology.FindEnvRefs(held)) > 0 {
				return "", false
			}
			return ref.Modify(held), ok
		})
		if expanded == value {
			break
		}
		value = expanded
	}
	return value
}

// branchResolver resolves the references left in a branch's values as the
// platform would for the pool (ServiceEnvScope).
type branchResolver struct {
	scope   ServiceEnvScope
	project ProjectEnvScope
	types   map[string]string // each service's type version
	shared  map[string]string // the Shared values zcp's key may read
	// env is zcp's own live env, where the platform keeps every service's
	// variables resolved as <host>_<KEY>, and the Shared values by name.
	env func(string) (string, bool, error)
}

// resolve is value with every reference resolved, or why the first that
// cannot be is not: a credential, the pool's own value, a name nothing gives,
// a value the platform has not resolved.
func (r branchResolver) resolve(value string) (resolved, why string) {
	resolved = replaceRefs(value, func(ref topology.EnvRef) (string, bool) {
		got, refused := r.ref(ref)
		why = cmpOr(why, refused)
		return got, refused == ""
	})
	if why != "" {
		return "", why
	}
	return resolved, ""
}

func (r branchResolver) ref(ref topology.EnvRef) (value, why string) {
	name := "${" + ref.Name + "}"
	if ref.Name == subdomainHostRef {
		return r.live(ref, "this project")
	}
	at := r.scope.classify("", ref, r.project)
	switch at.Kind {
	case EnvRefShared:
		if credentialValueKeys[ref.Name] || strings.HasPrefix(ref.Name, "ZCP_") {
			return "", fmt.Sprintf("it reads %s, which no copy gets", name)
		}
		if held, ok := r.shared[ref.Name]; ok && len(topology.FindEnvRefs(held)) == 0 {
			return ref.Modify(held), ""
		}
		return r.live(ref, "this project")
	case EnvRefHost:
		serviceType := r.types[at.Target.Service]
		if strings.HasPrefix(serviceType, zcpTypePrefix) || isPoolOrBoxCredential(at.Target.Key, serviceType) {
			return "", fmt.Sprintf("it reads %s, which no copy gets", name)
		}
		return r.live(ref, at.Target.Service)
	case EnvRefDefault:
		return ref.Modify(ref.Default), ""
	case EnvRefOwn:
		return "", fmt.Sprintf("it reads %s, a value of the pool itself, which only the platform resolves", name)
	case EnvRefEntry, EnvRefSelf:
		return "", fmt.Sprintf("it reads %s, which refers to itself", name)
	case EnvRefUnresolved:
	}
	return "", fmt.Sprintf("it reads %s, which nothing in this project provides", name)
}

// live is ref read from zcp's live env; owner is what a missing one is
// missing from.
func (r branchResolver) live(ref topology.EnvRef, owner string) (value, why string) {
	name := "${" + ref.Name + "}"
	value, held, err := r.env(ref.Name)
	switch {
	case err != nil:
		return "", fmt.Sprintf("zcp could not read %s", name)
	case held && len(topology.FindEnvRefs(value)) > 0:
		return "", fmt.Sprintf("it reads %s, which the platform has not resolved yet", name)
	case held:
		return ref.Modify(value), ""
	case ref.HasDefault:
		return ref.Modify(ref.Default), ""
	}
	return "", fmt.Sprintf("it reads %s, which %s does not have", name, owner)
}

// replaceRefs is value with each reference replacement answers replaced.
func replaceRefs(value string, replacement func(topology.EnvRef) (string, bool)) string {
	var b strings.Builder
	end := 0
	for _, ref := range topology.FindEnvRefs(value) {
		got, ok := replacement(ref)
		if !ok {
			continue
		}
		b.WriteString(value[end:ref.Start])
		b.WriteString(got)
		end = ref.End
	}
	b.WriteString(value[end:])
	return b.String()
}

// LeaseEnv is what a command run in the lease behind alias (`zcp run`) gets
// beside its container's own variables: the overlay its dev servers get
// (leaseReach), and one line for each variable it cannot give that the branch
// sets or that points at a part it leases, and for a read that failed. A caller never prints a value.
func LeaseEnv(ctx context.Context, d LeaseDeps, alias string) (env map[string]string, left []string, err error) {
	rec, err := loadLeaseRecord(d.StateDir, alias)
	if err != nil {
		return nil, nil, err
	}
	o, lease := d.overlayReads(), leaseTargetInfo(rec)
	values, err := o.leaseValues(ctx, lease)
	if err != nil {
		return nil, nil, err
	}
	reach, err := o.leaseReach(ctx, lease, values, nil)
	if err != nil {
		return nil, nil, err
	}
	for _, name := range reach.LeftToContainerEnv {
		if !reach.unleased[name] {
			left = append(left, reach.leftText(name))
		}
	}
	if len(reach.unread) > 0 {
		left = append(left, fmt.Sprintf("could not read %s, so an address of another part may be main's", strings.Join(reach.unread, ", ")))
	}
	return reach.overlay, left, nil
}
