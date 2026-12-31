-- SPDX-FileCopyrightText: 2026 Nawer Kezal
-- SPDX-License-Identifier: AGPL-3.0-only

-- +goose Up

-- Where a project wants its events sent: the mirror of WebhookEndpoint.
--
-- The signing secret is not here. It lives in a Kubernetes Secret, and how
-- the role that signs gets it is still to be decided
-- (docs/validation-phase0.md).
CREATE TABLE webhook_endpoints (
  id           uuid        PRIMARY KEY,
  tenant_id    uuid        NOT NULL REFERENCES tenants (id),
  project_id   uuid        NOT NULL REFERENCES projects (id),
  name         text        NOT NULL,
  url          text        NOT NULL,
  -- As declared: "email." and the type of the event.
  event_types  text[]      NOT NULL,
  -- The Kubernetes UID of the resource.
  external_id  text        NOT NULL UNIQUE,
  created_at   timestamptz NOT NULL DEFAULT now(),
  -- Set when the resource is deleted. The row stays: past deliveries refer
  -- to it.
  deleted_at   timestamptz
);

-- The lookup made for each event: who is subscribed in this project?
CREATE INDEX webhook_endpoints_project_idx ON webhook_endpoints (project_id) WHERE deleted_at IS NULL;

-- One row per event and subscribed endpoint: the queue, then the history.
CREATE TABLE webhook_deliveries (
  id           uuid        PRIMARY KEY,
  tenant_id    uuid        NOT NULL REFERENCES tenants (id),
  endpoint_id  uuid        NOT NULL REFERENCES webhook_endpoints (id),
  -- No foreign key: events are partitioned, and dropped with their partition.
  -- The id is a UUIDv7, which gives the partition to look into.
  event_id     uuid        NOT NULL,
  -- pending | delivered | dead (every attempt failed)
  -- | canceled (the endpoint was deleted first)
  status       text        NOT NULL DEFAULT 'pending',
  attempt      int         NOT NULL DEFAULT 0,
  next_at      timestamptz,            -- NULL once nothing more will be sent
  last_status  int,                    -- HTTP status of the last attempt
  created_at   timestamptz NOT NULL DEFAULT now(),
  CHECK (status IN ('pending', 'delivered', 'dead', 'canceled')),
  CHECK ((status = 'pending') = (next_at IS NOT NULL))
);

-- What is left to send, endpoint by endpoint.
CREATE INDEX webhook_deliveries_pending_idx ON webhook_deliveries (endpoint_id, next_at) WHERE status = 'pending';

-- +goose Down
DROP TABLE webhook_deliveries;
DROP TABLE webhook_endpoints;
