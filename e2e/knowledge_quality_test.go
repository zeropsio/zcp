//go:build e2e

// Tests for: e2e — knowledge quality verification against real Zerops API.
//
// Verifies that documented claims on the docs page agents/managed-services (ports, env vars, versions)
// match the real Zerops platform, catching documentation drift before it
// reaches LLMs via GetBriefing().
//
// Run: ZCP_API_KEY=... go test ./e2e/ -tags e2e -run TestE2E_KnowledgeQuality -v -timeout 120s

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/knowledge"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/schema"
)

// loadCatalogSnapshot reads schema_versions.json from the testdata directory.
// Falls back gracefully if the file is missing (catalog sync not run).
func loadCatalogSnapshot() []byte {
	data, err := os.ReadFile("../internal/knowledge/testdata/schema_versions.json")
	if err != nil {
		return nil
	}
	return data
}

// serviceClaim captures what the docs page agents/managed-services documents about a managed service type.
// Version validation is driven by the catalog snapshot (schema_versions.json),
// not hardcoded here. Ports, env vars, and normalizedName are hardcoded because
// they can't be derived from the catalog.
type serviceClaim struct {
	typePattern      string   // base type (e.g. "postgresql")
	normalizedName   string   // H2 section name on the page (e.g. "PostgreSQL")
	expectedPorts    []int    // ports that MUST exist on any running instance
	haOnlyPorts      []int    // ports only present in HA mode
	expectedEnvKeys  []string // auto-injected env var KEY names
	forbiddenEnvKeys []string // keys that must NOT exist
}

// serviceClaims defines port and env var expectations for managed service types.
// Version validation is driven by schema_versions.json (via catalogVersionsForType).
// Covers every entry in knowledge.ServiceNormalizerKeys() — kept in lockstep by
// the count assertion in Phase1/ClaimsTableCoversNormalizers (single-owner: when
// the normalizer drops a type, the claims table must drop it too, and vice versa).
var serviceClaims = []serviceClaim{
	{
		typePattern:    "postgresql",
		normalizedName: "PostgreSQL",

		expectedPorts:   []int{5432},
		haOnlyPorts:     []int{5433},
		expectedEnvKeys: []string{"hostname", "port", "portTls", "user", "password", "connectionString", "connectionTlsString", "dbName", "superUser", "superUserPassword"},
	},
	{
		typePattern:     "mariadb",
		normalizedName:  "MariaDB",
		expectedPorts:   []int{3306},
		expectedEnvKeys: []string{"hostname", "port", "projectId", "serviceId", "user", "password", "connectionString", "dbName"},
	},
	{
		typePattern:      "valkey",
		normalizedName:   "Valkey",
		expectedPorts:    []int{6379},
		haOnlyPorts:      []int{7000},
		expectedEnvKeys:  []string{"hostname", "port", "connectionString"},
		forbiddenEnvKeys: []string{"user", "password"},
	},
	{
		typePattern:     "elasticsearch",
		normalizedName:  "Elasticsearch",
		expectedPorts:   []int{9200},
		expectedEnvKeys: []string{"hostname", "port", "password"},
	},
	{
		typePattern:    "object-storage",
		normalizedName: "Object Storage",
		// No version, independent infra — ports not exposed on ServiceStack.
		expectedEnvKeys: []string{"apiUrl", "accessKeyId", "secretAccessKey", "bucketName"},
	},
	{
		typePattern:    "local-storage",
		normalizedName: "Local Storage",
		// Mount-based — no ports or env vars.
	},
	{
		// The key stays shared-storage (every seaweedfs/shared-storage
		// spelling folds to it); its card is SeaweedFS, the only shape the
		// platform still provisions.
		typePattern:    "shared-storage",
		normalizedName: "SeaweedFS",
		// No version, mount-based — no ports or env vars.
	},
	{
		typePattern:     "kafka",
		normalizedName:  "Kafka",
		expectedPorts:   []int{9092},
		expectedEnvKeys: []string{"hostname", "port", "user", "password"},
	},
	{
		typePattern:     "nats",
		normalizedName:  "NATS",
		expectedPorts:   []int{4222, 8222},
		expectedEnvKeys: []string{"hostname", "user", "password", "connectionString"},
	},
	{
		typePattern:     "meilisearch",
		normalizedName:  "Meilisearch",
		expectedPorts:   []int{7700},
		expectedEnvKeys: []string{"hostname", "masterKey", "defaultSearchKey", "defaultAdminKey"},
	},
	{
		typePattern:     "clickhouse",
		normalizedName:  "ClickHouse",
		expectedPorts:   []int{9000, 8123, 9004, 9005},
		expectedEnvKeys: []string{"hostname", "port", "portHttp", "portMysql", "portPostgresql", "portNative", "password", "superUserPassword", "dbName"},
	},
	{
		typePattern:     "qdrant",
		normalizedName:  "Qdrant",
		expectedPorts:   []int{6333, 6334},
		expectedEnvKeys: []string{"hostname", "port", "grpcPort", "apiKey", "readOnlyApiKey", "connectionString", "grpcConnectionString"},
	},
	{
		typePattern:     "typesense",
		normalizedName:  "Typesense",
		expectedPorts:   []int{8108},
		expectedEnvKeys: []string{"hostname", "port", "apiKey"},
	},
}

// knownBaseTypes contains all base type patterns recognized by the system.
// Merges serviceNormalizer + runtimeNormalizer keys.
var knownBaseTypes = map[string]bool{
	// Services (from serviceNormalizer)
	"postgresql": true, "mariadb": true, "valkey": true, "keydb": true,
	"elasticsearch": true, "object-storage": true, "objectstorage": true,
	"local-storage": true, "shared-storage": true, "kafka": true, "nats": true, "meilisearch": true,
	"clickhouse": true, "qdrant": true, "typesense": true, "rabbitmq": true,
	// Runtimes (from runtimeNormalizer)
	"php": true, "php-nginx": true, "php-apache": true, "nodejs": true,
	"bun": true, "deno": true, "python": true, "go": true, "java": true,
	"dotnet": true, "rust": true, "elixir": true, "gleam": true,
	"ruby": true, "static": true, "docker": true, "alpine": true, "ubuntu": true,
}

func TestE2E_KnowledgeQuality(t *testing.T) {
	h := newHarness(t)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// --- Setup: load catalog snapshot for version validation ---
	catalogSnapshot := loadCatalogSnapshot()
	if catalogSnapshot == nil {
		t.Log("WARNING: schema_versions.json not found — run 'make catalog-sync'. Skipping catalog version checks.")
	}

	// --- Setup: load knowledge store ---
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("load embedded store: %v", err)
	}

	// --- Setup: public schema is the authority for schema-listed platform types ---
	// The stack-types catalog API was removed; the committed embedded schema
	// (refreshed via `make schema-sync`) is now the canonical public set of
	// composite/bare service types. Its ImportYml.ServiceTypes drives version
	// validation and discovered-type membership checks below.
	schemas := schema.Embedded()
	if schemas.ImportYml == nil || len(schemas.ImportYml.ServiceTypes) == 0 {
		t.Fatal("embedded import schema has no service types")
	}

	services, err := h.client.ListServicesDirect(ctx, h.projectID)
	if err != nil {
		t.Fatalf("list services: %v", err)
	}

	// Filter to user-visible services.
	var userServices []platform.ServiceStack
	for _, svc := range services {
		if !svc.IsSystem() {
			userServices = append(userServices, svc)
		}
	}

	// Build claims lookup.
	claimsByType := make(map[string]serviceClaim)
	for _, c := range serviceClaims {
		claimsByType[c.typePattern] = c
	}

	// Fetch env vars for managed services (services with a claim).
	type serviceWithEnv struct {
		svc  platform.ServiceStack
		envs []platform.ServiceEnvVar
	}
	byType := groupByBaseType(userServices)
	managedWithEnvs := make(map[string][]serviceWithEnv)

	for bt, svcs := range byType {
		if _, hasClaim := claimsByType[bt]; !hasClaim {
			continue
		}
		for _, svc := range svcs {
			envs, envErr := h.client.GetServiceEnv(ctx, svc.ID)
			if envErr != nil {
				t.Fatalf("get env for %s: %v", svc.Name, envErr)
			}
			managedWithEnvs[bt] = append(managedWithEnvs[bt], serviceWithEnv{svc: svc, envs: envs})
		}
	}

	activeVersions := activeVersionSet(schemas)

	// --- Phase 1: Knowledge Self-Consistency ---

	t.Run("Phase1", func(t *testing.T) {
		// ClaimsTableCoversNormalizers: the claims table is in exact lockstep
		// with the single owner of service-card coverage — knowledge.serviceNormalizer.
		// Keys derive from knowledge.ServiceNormalizerKeys() (not a hand-copied
		// list), so a type dropped from the normalizer (keydb/rabbitmq retirement)
		// cannot leave a stale claim that would FAIL ServiceCardExists on the next run.
		t.Run("ClaimsTableCoversNormalizers", func(t *testing.T) {
			normalizerKeys := knowledge.ServiceNormalizerKeys()

			// Count equality first: any divergence in size is the single-owner
			// drift this test exists to catch (a type added/dropped on one side only).
			if len(serviceClaims) != len(normalizerKeys) {
				t.Errorf("serviceClaims has %d entries but serviceNormalizer has %d (%v) — keep them in lockstep",
					len(serviceClaims), len(normalizerKeys), normalizerKeys)
			}

			// Forward: every serviceNormalizer key has a claim.
			for _, key := range normalizerKeys {
				if _, ok := claimsByType[key]; !ok {
					t.Errorf("serviceNormalizer key %q has no claims table entry", key)
				}
			}
			// Reverse: every claim has a normalizer key.
			normSet := make(map[string]bool, len(normalizerKeys))
			for _, k := range normalizerKeys {
				normSet[k] = true
			}
			for _, c := range serviceClaims {
				if !normSet[c.typePattern] {
					t.Errorf("claims entry %q not in serviceNormalizer", c.typePattern)
				}
			}
		})

		for _, claim := range serviceClaims {
			claim := claim

			// BriefingLoads: GetBriefing returns non-empty content containing the normalized name.
			t.Run("BriefingLoads/"+claim.typePattern, func(t *testing.T) {
				briefing, briefErr := store.GetBriefing("", []string{claim.typePattern}, "", schemas)
				if briefErr != nil {
					t.Fatalf("GetBriefing: %v", briefErr)
				}
				if briefing == "" {
					t.Error("GetBriefing returned empty content")
				}
				if !strings.Contains(briefing, claim.normalizedName) {
					t.Errorf("briefing does not contain normalized name %q", claim.normalizedName)
				}
			})

			// ServiceCardExists: H2 section exists on the page.
			t.Run("ServiceCardExists/"+claim.typePattern, func(t *testing.T) {
				doc, docErr := store.Get("zerops://docs/agents/managed-services")
				if docErr != nil {
					t.Fatalf("get agents/managed-services: %v", docErr)
				}
				sections := doc.H2Sections()
				if _, ok := sections[claim.normalizedName]; !ok {
					var available []string
					for name := range sections {
						available = append(available, name)
					}
					t.Errorf("no H2 section %q on agents/managed-services (available: %v)", claim.normalizedName, available)
				}
			})

			// CatalogVersionsActive: each version in the catalog snapshot for this type
			// must be ACTIVE in the live platform (catches catalog snapshot staleness).
			catalogVers := catalogVersionsForType(catalogSnapshot, claim.typePattern)
			for _, ver := range catalogVers {
				fullName := claim.typePattern + "@" + ver
				t.Run("CatalogVersionActive/"+fullName, func(t *testing.T) {
					if !activeVersions[fullName] {
						t.Errorf("catalog snapshot version %s not ACTIVE in live platform — run 'make catalog-sync'", fullName)
					}
				})
			}
		}
	})

	// --- Phase 2: API Verification (against running services) ---

	t.Run("Phase2", func(t *testing.T) {
		// TypeFormat: every user-visible service's type is a known/valid
		// platform type per the embedded schema (the authority since the
		// stack-types API was removed). HasServiceType is composite/bare
		// equivalence-aware. The knownBaseTypes log stays as supplementary
		// normalizer-coverage info.
		for _, svc := range userServices {
			svc := svc
			t.Run("TypeFormat/"+svc.Name, func(t *testing.T) {
				versionName := svc.ServiceStackTypeInfo.ServiceStackTypeVersionName
				if versionName == "" {
					t.Error("empty ServiceStackTypeVersionName")
					return
				}
				if !schemas.HasServiceType(versionName) {
					t.Errorf("discovered service type %q is not a valid platform type per embedded schema — run 'make schema-sync'", versionName)
				}
				base := kqBaseType(versionName)
				if !knownBaseTypes[base] {
					t.Logf("unrecognized base type %q (full: %s) — not in serviceNormalizer or runtimeNormalizer", base, versionName)
				}
			})
		}

		// Ports and EnvVars: check against claims for running managed services.
		// Tracking counters surface coverage at end of Phase 2 — a fresh E2E project
		// project with zero managed services would otherwise pass silently
		// despite validating zero claims.
		var validatedTypes int
		validatedSet := make(map[string]bool)
		for bt, svcsWithEnv := range managedWithEnvs {
			claim := claimsByType[bt]
			for _, swe := range svcsWithEnv {
				swe := swe

				if len(claim.expectedPorts) > 0 {
					t.Run("Ports/"+swe.svc.Name, func(t *testing.T) {
						portSet := make(map[int]bool)
						for _, p := range swe.svc.Ports {
							portSet[p.Port] = true
						}
						for _, ep := range claim.expectedPorts {
							if !portSet[ep] {
								t.Errorf("expected port %d not found (have: %s)", ep, formatPorts(swe.svc.Ports))
							}
						}
						if swe.svc.Mode == "HA" {
							for _, hp := range claim.haOnlyPorts {
								if !portSet[hp] {
									t.Errorf("expected HA-only port %d not found (have: %s)", hp, formatPorts(swe.svc.Ports))
								}
							}
						}
					})
					validatedSet[bt] = true
				}

				if len(claim.expectedEnvKeys) > 0 || len(claim.forbiddenEnvKeys) > 0 {
					t.Run("EnvVars/"+swe.svc.Name, func(t *testing.T) {
						keys := kqEnvKeySet(swe.envs)
						for _, ek := range claim.expectedEnvKeys {
							if !keys[ek] {
								// Only log key names, never values.
								t.Errorf("expected env key %q not found (have %d keys)", ek, len(keys))
							}
						}
						for _, fk := range claim.forbiddenEnvKeys {
							if keys[fk] {
								t.Errorf("forbidden env key %q exists but should not", fk)
							}
						}
					})
					validatedSet[bt] = true
				}
			}
		}
		validatedTypes = len(validatedSet)

		// Coverage gate: count claim types worth testing, fail loudly if we
		// validated none of them. A test that silently skips its entire
		// purpose is a false-green; better to surface "no managed services
		// in project — provision at least one to exercise this contract."
		var expectedTypes int
		var missing []string
		for _, claim := range serviceClaims {
			if len(claim.expectedPorts) == 0 && len(claim.expectedEnvKeys) == 0 {
				continue
			}
			expectedTypes++
			if !validatedSet[claim.typePattern] {
				missing = append(missing, claim.typePattern)
			}
		}
		t.Logf("Phase 2 coverage: validated %d of %d managed service types (missing: %v)",
			validatedTypes, expectedTypes, missing)
		if expectedTypes > 0 && validatedTypes == 0 {
			// Visible warning in the run log without failing — operators see
			// "0 of N validated" in CI summary and can choose to provision
			// services. Strict fail-on-empty is opt-in via ZCP_E2E_REQUIRE_MANAGED.
			msg := fmt.Sprintf("Phase 2 validated 0 of %d claim types — the E2E project has no managed services running. "+
				"Provision at least postgresql or valkey to exercise this contract.", expectedTypes)
			if os.Getenv("ZCP_E2E_REQUIRE_MANAGED") != "" {
				t.Error(msg)
			} else {
				t.Log("WARNING: " + msg)
			}
		}
	})

	// --- Phase 3: Recipe Version Drift ---

	t.Run("Phase3", func(t *testing.T) {
		recipes := store.ListRecipes()
		if len(recipes) == 0 {
			t.Fatal("no recipes found in store")
		}

		for _, name := range recipes {
			content, recipeErr := store.GetRecipe(name, "")
			if recipeErr != nil {
				t.Errorf("get recipe %s: %v", name, recipeErr)
				continue
			}

			versions := recipeServiceTypeRefs(content)
			for _, v := range versions {
				t.Run("RecipeVersion/"+name+"/"+v, func(t *testing.T) {
					if !activeVersions[v] {
						t.Errorf("recipe %q references version %s which is not ACTIVE in platform catalog", name, v)
					}
				})
			}
		}
	})
}

// --- Helpers ---

// catalogVersionsForType returns public-schema versions for a base type from the catalog snapshot.
// E.g., catalogVersionsForType(data, "postgresql") → ["14", "16", "17", "18"].
func catalogVersionsForType(snapshotJSON []byte, baseType string) []string {
	if snapshotJSON == nil {
		return nil
	}
	var snap struct {
		Versions []string `json:"versions"`
	}
	if err := json.Unmarshal(snapshotJSON, &snap); err != nil {
		return nil
	}
	prefix := baseType + "@"
	var versions []string
	for _, v := range snap.Versions {
		if strings.HasPrefix(v, prefix) {
			versions = append(versions, strings.TrimPrefix(v, prefix))
		}
	}
	return versions
}

// kqBaseType extracts the base type from a versioned string: "postgresql@16" → "postgresql".
func kqBaseType(versionName string) string {
	base, _, _ := strings.Cut(versionName, "@")
	return base
}

// groupByBaseType groups services by their base type pattern.
func groupByBaseType(svcs []platform.ServiceStack) map[string][]platform.ServiceStack {
	groups := make(map[string][]platform.ServiceStack)
	for _, svc := range svcs {
		bt := kqBaseType(svc.ServiceStackTypeInfo.ServiceStackTypeVersionName)
		groups[bt] = append(groups[bt], svc)
	}
	return groups
}

// kqEnvKeySet builds a set of env var key names.
func kqEnvKeySet(envs []platform.ServiceEnvVar) map[string]bool {
	set := make(map[string]bool, len(envs))
	for _, e := range envs {
		set[e.Key] = true
	}
	return set
}

// activeVersionSet builds a set of all valid service-type version names from the
// embedded import schema. The schema's ServiceTypes enum IS the authoritative set
// of types the platform currently accepts (the stack-types catalog API was
// removed); a type@version present here is, by construction, active.
func activeVersionSet(schemas *schema.Schemas) map[string]bool {
	set := make(map[string]bool)
	if schemas == nil || schemas.ImportYml == nil {
		return set
	}
	for _, t := range schemas.ImportYml.ServiceTypes {
		set[t] = true
	}
	return set
}

// formatPorts returns a human-readable list of port numbers from a Port slice.
func formatPorts(ports []platform.Port) string {
	nums := make([]string, len(ports))
	for i, p := range ports {
		nums[i] = fmt.Sprintf("%d", p.Port)
	}
	return strings.Join(nums, ", ")
}

// recipeServiceTypeRefs extracts type@version references from recipe content.
// Only captures `type:` fields (import.yml service creation) — these MUST be in the
// service stack catalog. Ignores `base:` fields (zerops.yml build/runtime images)
// because build bases use a different image catalog than service stack types.
// E.g., `php@8.4` is a valid build base but not a service stack type (only
// `php-nginx@8.4` and `php-apache@8.4` exist as service types).
var recipeTypeRefRe = regexp.MustCompile(`type:\s*(\S+@\S+)`)
var recipeTypeArrayRe = regexp.MustCompile(`type:\s*\[([^\]]+)\]`)

func recipeServiceTypeRefs(content string) []string {
	seen := make(map[string]bool)
	var refs []string

	addRef := func(v string) {
		v = strings.TrimSpace(v)
		v = strings.TrimRight(v, ",]\"'`*.")
		if v == "" || seen[v] || !strings.Contains(v, "@") {
			return
		}
		if strings.HasSuffix(v, "@latest") {
			return
		}
		// Skip types without versioned platform catalog entries.
		base, _, _ := strings.Cut(v, "@")
		if base == "static" || base == "object-storage" || base == "shared-storage" {
			return
		}
		seen[v] = true
		refs = append(refs, v)
	}

	// Array values: type: [nodejs@22, bun@1.3]
	for _, match := range recipeTypeArrayRe.FindAllStringSubmatch(content, -1) {
		for _, part := range strings.Split(match[1], ",") {
			addRef(part)
		}
	}

	// Single values: type: nodejs@22
	for _, match := range recipeTypeRefRe.FindAllStringSubmatch(content, -1) {
		v := match[1]
		if strings.HasPrefix(v, "[") {
			continue
		}
		addRef(v)
	}

	return refs
}
