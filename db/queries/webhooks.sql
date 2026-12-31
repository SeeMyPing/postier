-- SPDX-FileCopyrightText: 2026 Nawer Kezal
-- SPDX-License-Identifier: AGPL-3.0-only

-- name: UpsertWebhookEndpoint :exec
INSERT INTO webhook_endpoints (id, tenant_id, project_id, name, url, event_types, external_id)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (external_id) DO UPDATE
  SET project_id = EXCLUDED.project_id,
      name = EXCLUDED.name,
      url = EXCLUDED.url,
      event_types = EXCLUDED.event_types,
      deleted_at = NULL;

-- name: RetireWebhookEndpoint :exec
-- The resource is gone: nothing more is sent, and what was sent stays on
-- record. A transaction that saw the endpoint alive may still add a delivery
-- after this one commits: whoever sends must check deleted_at as well.
WITH retired AS (
  UPDATE webhook_endpoints SET deleted_at = now()
  WHERE external_id = $1 AND deleted_at IS NULL
  RETURNING id
)
UPDATE webhook_deliveries d SET status = 'canceled', next_at = NULL
FROM retired
WHERE d.endpoint_id = retired.id AND d.status = 'pending';
