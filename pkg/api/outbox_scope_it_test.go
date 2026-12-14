//go:build testutils

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	coreMigrations "github.com/cto-up/core-lib/pkg/core/db/migration"
	coreTestutils "github.com/cto-up/core-lib/pkg/core/db/testutils"
	"github.com/cto-up/core-lib/pkg/shared/auth"
	connectionRepository "github.com/cto-up/core-lib/pkg/shared/repository"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"

	api "github.com/cto-up/outbox-lib/api/openapi"
	"github.com/cto-up/outbox-lib/pkg/db"
	"github.com/cto-up/outbox-lib/pkg/db/migration"
)

// itPool is a throwaway Postgres container with the migrations applied, never a
// developer database. `make test-it` runs the tests that need it.
func itPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, cleanup, err := coreTestutils.SetupPostgresContainer()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	sqlDB, err := connectionRepository.ConnectDB(coreTestutils.DB_CONNECTION)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	fsys, err := connectionRepository.NewMapFS(coreMigrations.FS, migration.FS)
	if err != nil {
		t.Fatal(err)
	}
	prov, err := goose.NewProvider(goose.DialectPostgres, sqlDB, fsys)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prov.Up(context.Background()); err != nil {
		t.Fatal(err)
	}
	return pool
}

func callAs(role, tenant, method, path string, h *OutboxHandler) (int, []byte) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(auth.AUTH_TENANT_ID_KEY, tenant)
		c.Set(auth.AUTH_CLAIMS, map[string]interface{}{role: true})
	})
	api.RegisterHandlers(router, h)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(method, "/admin-api/v1/outbox/messages"+path, nil))
	return w.Code, w.Body.Bytes()
}

// office#835
func TestAnAdminReachesOnlyTheirOwnMessages_Integration(t *testing.T) {
	ctx := context.Background()
	pool := itPool(t)
	sent := make(chan struct{}, 10)
	h := NewOutboxHandler(db.NewStore(pool), func(context.Context) { sent <- struct{}{} })
	mine, other := "a", "b"

	add := func(tenant *string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO outb_outbox_messages (event_type, target_url, status, attempts, tenant_id)
			VALUES ('it', 'https://example.com', 'dead', 5, $1) RETURNING id`, tenant).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	state := func(id uuid.UUID) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx, `SELECT coalesce((SELECT status || ' ' || attempts FROM outb_outbox_messages WHERE id = $1), 'gone')`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	do := func(role, verb string, id uuid.UUID) int {
		if verb == "retry" {
			code, _ := callAs(role, mine, http.MethodPost, "/"+id.String()+"/retry", h)
			return code
		}
		code, _ := callAs(role, mine, http.MethodDelete, "/"+id.String(), h)
		return code
	}

	for name, owner := range map[string]*string{"another tenant's": &other, "a tenantless": nil} {
		id := add(owner)
		for _, verb := range []string{"retry", "delete"} {
			if code := do("ADMIN", verb, id); code != http.StatusNotFound || state(id) != "dead 5" {
				t.Errorf("an admin's %s of %s message = %d, now %s", verb, name, code, state(id))
			}
		}
	}
	select {
	case <-sent:
		t.Error("a refused retry started the dispatcher")
	case <-time.After(50 * time.Millisecond):
	}
	for _, role := range []string{"ADMIN", "SUPER_ADMIN"} {
		for _, verb := range []string{"retry", "delete"} {
			if code := do(role, verb, uuid.New()); code != http.StatusNotFound {
				t.Errorf("%s: %s of an unknown message = %d, want 404", role, verb, code)
			}
		}
	}
	for _, tc := range []struct {
		role  string
		owner *string
	}{{"ADMIN", &mine}, {"SUPER_ADMIN", &mine}, {"SUPER_ADMIN", &other}, {"SUPER_ADMIN", nil}} {
		id := add(tc.owner)
		if code := do(tc.role, "retry", id); code != http.StatusOK || state(id) != "pending 0" {
			t.Errorf("%s retries = %d, now %s", tc.role, code, state(id))
		}
		if code := do(tc.role, "delete", id); code != http.StatusNoContent || state(id) != "gone" {
			t.Errorf("%s deletes = %d, now %s", tc.role, code, state(id))
		}
	}

	if _, err := pool.Exec(ctx, `INSERT INTO outb_outbox_messages (event_type, target_url, tenant_id)
		SELECT 'many', 'https://example.com', 'a' FROM generate_series(1, 120)`); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]int{
		"page_size=100": 100, "page_size=101": 100, "page_size=2000000000": 100, "page_size=100&page=2": 20, "": 50,
		"page=9000000000000000000": 0,
	} {
		code, body := callAs("ADMIN", mine, http.MethodGet, "?event_type=many&"+query, h)
		var rows []api.OutboxMessage
		if err := json.Unmarshal(body, &rows); code != http.StatusOK || err != nil || len(rows) != want {
			t.Errorf("list %s = %d, %d rows, want %d: %s", query, code, len(rows), want, fmt.Sprintf("%.100s", body))
		}
	}
}
