package ops

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/discover.go | if env["key"] == envKeyConnectionString && isSQLServiceType(svc.Type) { → if env["key"] == envKeyConnectionString && !isSQLServiceType(svc.Type) {
func TestDiscover_DISQLDBName_NotesTheDatabaseNameOnlyForSQL(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithProject(&platform.Project{ID: "proj-1", Name: "myproject", Status: "ACTIVE"}).
		WithServices([]platform.ServiceStack{
			{ID: "svc-db", Name: "db", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "postgresql@18"}},
			{ID: "svc-cache", Name: "cache", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "valkey@7.2"}},
		}).
		WithServiceEnv("svc-db", []platform.ServiceEnvVar{
			{ID: "d1", Key: "connectionString", Content: "postgresql://db:p@db:5432"},
			{ID: "d2", Key: "dbName", Content: "db"},
		}).
		WithServiceEnv("svc-cache", []platform.ServiceEnvVar{
			{ID: "c1", Key: "connectionString", Content: "redis://cache:p@cache:6379"},
		})

	result, err := Discover(context.Background(), mock, "proj-1", "", true, false, false)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	want := "`${db_connectionString}` names no database: a client that needs one (Django, Prisma, SQLAlchemy, Sequelize, ...) reads `${db_connectionString}/${db_dbName}`."
	if !slices.Contains(result.Notes, want) {
		t.Errorf("notes lack the database name for db: %q", result.Notes)
	}
	for _, n := range result.Notes {
		if strings.Contains(n, "cache_connectionString") {
			t.Errorf("a cache got the SQL note: %q", n)
		}
	}
}
