// SPDX-FileCopyrightText: 2026 Nawer Kezal
// SPDX-License-Identifier: AGPL-3.0-only

package integration

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/SeeMyPing/postier/internal/domain"
	"github.com/SeeMyPing/postier/internal/store"
	"github.com/SeeMyPing/postier/internal/store/sqlcgen"
)

// TestWebhookTablesRights: the system role owns the life of endpoints and
// deliveries. The role of the entry points finds who is subscribed and adds
// deliveries, nothing else.
func TestWebhookTablesRights(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	upsert := func(url string) {
		t.Helper()
		if err := e.system.Q().UpsertWebhookEndpoint(ctx, sqlcgen.UpsertWebhookEndpointParams{
			ID: domain.NewID(), TenantID: e.tenantID, ProjectID: e.projectID, Name: "acme/events",
			Url: url, EventTypes: []string{"email.accepted"}, ExternalID: "uid-1",
		}); err != nil {
			t.Fatalf("postier_system cannot write an endpoint: %v", err)
		}
	}
	upsert("https://hooks.acme.test/v1")
	upsert("https://hooks.acme.test/v2")

	if err := e.app.InTenantTx(ctx, e.tenantID, func(tx store.TenantTx) error {
		var endpointID uuid.UUID
		if err := tx.Tx().QueryRow(ctx, `
			SELECT id FROM webhook_endpoints
			WHERE project_id = $1 AND deleted_at IS NULL AND 'email.accepted' = ANY(event_types)`,
			e.projectID).Scan(&endpointID); err != nil {
			return err
		}
		_, err := tx.Tx().Exec(ctx, `
			INSERT INTO webhook_deliveries (id, tenant_id, endpoint_id, event_id, next_at)
			VALUES ($1, $2, $3, $4, now())`, domain.NewID(), e.tenantID, endpointID, domain.NewID())
		return err
	}); err != nil {
		t.Fatalf("postier_app cannot add a delivery: %v", err)
	}
	for _, stmt := range []string{
		"INSERT INTO webhook_endpoints SELECT * FROM webhook_endpoints",
		"UPDATE webhook_endpoints SET url = 'https://elsewhere.test/'",
		"DELETE FROM webhook_endpoints",
		"UPDATE webhook_deliveries SET status = 'delivered', next_at = NULL",
		"DELETE FROM webhook_deliveries",
	} {
		if _, err := e.app.Raw().Exec(ctx, stmt); err == nil {
			t.Errorf("postier_app was allowed to run: %s", stmt)
		}
	}

	if err := e.system.Q().RetireWebhookEndpoint(ctx, "uid-1"); err != nil {
		t.Fatalf("postier_system cannot retire an endpoint: %v", err)
	}
	if n := e.count(t, `
		SELECT count(*) FROM webhook_deliveries d JOIN webhook_endpoints e ON e.id = d.endpoint_id
		WHERE d.status = 'canceled' AND d.next_at IS NULL AND e.deleted_at IS NOT NULL
		  AND e.url = 'https://hooks.acme.test/v2'`); n != 1 {
		t.Errorf("%d canceled deliveries of the retired endpoint, want 1", n)
	}
}
