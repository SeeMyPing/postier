// SPDX-FileCopyrightText: 2026 Nawer Kezal
// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	postierv1 "github.com/SeeMyPing/postier/api/v1alpha1"
	"github.com/SeeMyPing/postier/internal/domain"
)

func newEndpoint(name string) *postierv1.WebhookEndpoint {
	return &postierv1.WebhookEndpoint{
		ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: name},
		Spec: postierv1.WebhookEndpointSpec{
			ProjectRef: postierv1.ProjectReference{Name: "shop"},
			URL:        "https://hooks.acme.example/postier",
			EventTypes: []postierv1.WebhookEventType{"email.delivered", "email.bounced"},
		},
	}
}

func endpointConds(e *postierv1.WebhookEndpoint) func() []metav1.Condition {
	return func() []metav1.Condition { return e.Status.Conditions }
}

// signingSecret returns the signing secret a Secret holds, or "".
func (s *suite) signingSecret(name string) string {
	var secret corev1.Secret
	if err := s.client.Get(context.Background(), types.NamespacedName{Namespace: "acme", Name: name}, &secret); err != nil {
		return ""
	}
	return string(secret.Data[postierv1.SecretKeySigningSecret])
}

type endpointRow struct {
	id                    uuid.UUID
	tenant, project, name string
	url                   string
	eventTypes            []string
	deleted               bool
}

func (s *suite) endpointRow(uid types.UID) endpointRow {
	s.t.Helper()
	var r endpointRow
	if err := s.db.QueryRow(context.Background(), `
		SELECT e.id, t.name, p.name, e.name, e.url, e.event_types, e.deleted_at IS NOT NULL
		FROM webhook_endpoints e JOIN tenants t ON t.id = e.tenant_id JOIN projects p ON p.id = e.project_id
		WHERE e.external_id = $1`, string(uid)).
		Scan(&r.id, &r.tenant, &r.project, &r.name, &r.url, &r.eventTypes, &r.deleted); err != nil {
		s.t.Fatal(err)
	}
	return r
}

// addDelivery inserts a delivery, as writing an event will.
func (s *suite) addDelivery(endpointID uuid.UUID, status string) uuid.UUID {
	s.t.Helper()
	id := domain.NewID()
	if _, err := s.db.Exec(context.Background(), `
		INSERT INTO webhook_deliveries (id, tenant_id, endpoint_id, event_id, status, next_at)
		SELECT $1, tenant_id, id, $2, $3::text, CASE WHEN $3::text = 'pending' THEN now() END
		FROM webhook_endpoints WHERE id = $4`, id, domain.NewID(), status, endpointID); err != nil {
		s.t.Fatal(err)
	}
	return id
}

func (s *suite) deliveryStatus(id uuid.UUID) string {
	s.t.Helper()
	var status string
	if err := s.db.QueryRow(context.Background(), "SELECT status FROM webhook_deliveries WHERE id = $1", id).Scan(&status); err != nil {
		s.t.Fatal(err)
	}
	return status
}

func TestWebhookEndpointLifecycle(t *testing.T) {
	s := newSuite(t)
	ctx := context.Background()
	s.namespace("acme")

	// 1. Declared, without a Secret: the operator creates one, and mirrors
	// the resource.
	endpoint := newEndpoint("events")
	s.create(endpoint)
	s.ready(endpoint, endpointConds(endpoint), metav1.ConditionTrue, "Synced")
	secret := s.signingSecret("events")
	if _, err := domain.ParseWebhookSecret(secret); err != nil {
		t.Fatalf("the generated Secret: %v", err)
	}
	if endpoint.Status.SecretName != "events" || endpoint.Status.ObservedGeneration != endpoint.Generation {
		t.Errorf("status: %+v", endpoint.Status)
	}
	var owned corev1.Secret
	if err := s.client.Get(ctx, client.ObjectKeyFromObject(endpoint), &owned); err != nil || !metav1.IsControlledBy(&owned, endpoint) {
		t.Errorf("the generated Secret does not belong to the endpoint: %v", err)
	}
	row := s.endpointRow(endpoint.UID)
	if row.tenant != "acme" || row.project != "shop" || row.name != "acme/events" || row.deleted ||
		row.url != "https://hooks.acme.example/postier" || !slices.Equal(row.eventTypes, []string{"email.delivered", "email.bounced"}) {
		t.Fatalf("row: %+v", row)
	}

	// 2. Changed. The row follows, and stays the same row.
	endpoint.Spec.URL = "https://hooks.acme.example/v2?source=postier"
	endpoint.Spec.EventTypes = []postierv1.WebhookEventType{"email.complained"}
	if err := s.client.Update(ctx, endpoint); err != nil {
		t.Fatal(err)
	}
	s.eventually("the row to follow the spec", func() bool {
		r := s.endpointRow(endpoint.UID)
		return r.id == row.id && r.url == endpoint.Spec.URL && slices.Equal(r.eventTypes, []string{"email.complained"})
	}, nil)
	if s.signingSecret("events") != secret {
		t.Error("changing the endpoint changed its signing secret")
	}

	// 3. The Secret is deleted: another one is issued.
	if err := s.client.Delete(ctx, &owned); err != nil {
		t.Fatal(err)
	}
	s.eventually("a new signing secret", func() bool {
		now := s.signingSecret("events")
		return now != "" && now != secret
	}, nil)

	// 4. Deleted. Nothing more is sent to it, its history stays, and the
	// other endpoints are left alone.
	other := newEndpoint("other")
	s.create(other)
	s.ready(other, endpointConds(other), metav1.ConditionTrue, "Synced")
	sent, dead := s.addDelivery(row.id, "delivered"), s.addDelivery(row.id, "dead")
	waiting := s.addDelivery(row.id, "pending")
	elsewhere := s.addDelivery(s.endpointRow(other.UID).id, "pending")
	if err := s.client.Delete(ctx, endpoint); err != nil {
		t.Fatal(err)
	}
	s.eventually("the endpoint to go", func() bool {
		return apierrors.IsNotFound(s.client.Get(ctx, client.ObjectKeyFromObject(endpoint), endpoint))
	}, nil)
	if r := s.endpointRow(endpoint.UID); r.id != row.id || !r.deleted {
		t.Errorf("row of the deleted endpoint: %+v", r)
	}
	for id, want := range map[uuid.UUID]string{sent: "delivered", dead: "dead", waiting: "canceled", elsewhere: "pending"} {
		if got := s.deliveryStatus(id); got != want {
			t.Errorf("a delivery is %q after the deletion, want %q", got, want)
		}
	}
	if s.endpointRow(other.UID).deleted {
		t.Error("deleting an endpoint retired another")
	}

	// 5. Declared again under the same name: a new endpoint, without the
	// history of the first.
	again := newEndpoint("events")
	s.create(again)
	s.ready(again, endpointConds(again), metav1.ConditionTrue, "Synced")
	if s.endpointRow(again.UID).id == row.id || !s.endpointRow(endpoint.UID).deleted {
		t.Error("the new endpoint took over the row of the deleted one")
	}
}

// TestWebhookEndpointUsesExistingSecret: a Secret that is already there is
// used, and never written to.
func TestWebhookEndpointUsesExistingSecret(t *testing.T) {
	s := newSuite(t)
	ctx := context.Background()
	s.namespace("acme")

	mine := domain.NewWebhookSecret()
	s.create(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "mine"},
		Data:       map[string][]byte{postierv1.SecretKeySigningSecret: []byte(mine)},
	})
	endpoint := newEndpoint("own-secret")
	endpoint.Spec.SecretName = "mine"
	s.create(endpoint)
	s.ready(endpoint, endpointConds(endpoint), metav1.ConditionTrue, "Synced")
	var secret corev1.Secret
	if err := s.client.Get(ctx, types.NamespacedName{Namespace: "acme", Name: "mine"}, &secret); err != nil {
		t.Fatal(err)
	}
	if string(secret.Data[postierv1.SecretKeySigningSecret]) != mine || len(secret.OwnerReferences) != 0 || len(secret.Labels) != 0 {
		t.Error("the operator changed a Secret it did not create")
	}
	for _, other := range []string{"other", ""} {
		changed := endpoint.DeepCopy()
		changed.Spec.SecretName = other
		if err := s.client.Update(ctx, changed); !apierrors.IsInvalid(err) {
			t.Errorf("changing secretName to %q: %v", other, err)
		}
	}

	// One that holds no usable signing secret: said so, without showing it,
	// and not repaired.
	const weak = "whsec_dG9vLXNob3J0"
	s.create(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "weak"},
		Data:       map[string][]byte{postierv1.SecretKeySigningSecret: []byte(weak)},
	})
	bad := newEndpoint("weak")
	s.create(bad)
	s.ready(bad, endpointConds(bad), metav1.ConditionFalse, "SecretInvalid")
	if strings.Contains(bad.Status.Conditions[0].Message, weak) {
		t.Error("the status shows the signing secret")
	}
	if s.signingSecret("weak") != weak {
		t.Error("the operator overwrote a Secret it did not create")
	}
	var rows int
	if err := s.db.QueryRow(ctx, "SELECT count(*) FROM webhook_endpoints WHERE external_id = $1", string(bad.UID)).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("an endpoint that cannot be signed for was registered: %d rows, %v", rows, err)
	}
}

// TestWebhookEndpointValidation: what the API server refuses on its own.
func TestWebhookEndpointValidation(t *testing.T) {
	s := newSuite(t)
	ctx := context.Background()
	s.namespace("acme")

	for name, breakIt := range map[string]func(*postierv1.WebhookEndpointSpec){
		"no url":             func(e *postierv1.WebhookEndpointSpec) { e.URL = "" },
		"http":               func(e *postierv1.WebhookEndpointSpec) { e.URL = "http://hooks.acme.example/" },
		"other scheme":       func(e *postierv1.WebhookEndpointSpec) { e.URL = "ftp://hooks.acme.example/" },
		"no host":            func(e *postierv1.WebhookEndpointSpec) { e.URL = "https:///path" },
		"only a port":        func(e *postierv1.WebhookEndpointSpec) { e.URL = "https://:443/" },
		"bad port":           func(e *postierv1.WebhookEndpointSpec) { e.URL = "https://hooks.acme.example:port/" },
		"credentials":        func(e *postierv1.WebhookEndpointSpec) { e.URL = "https://user:pass@hooks.acme.example/" },
		"fragment":           func(e *postierv1.WebhookEndpointSpec) { e.URL = "https://hooks.acme.example/#part" },
		"space":              func(e *postierv1.WebhookEndpointSpec) { e.URL = "https://hooks.acme.example/a b" },
		"no event type":      func(e *postierv1.WebhookEndpointSpec) { e.EventTypes = []postierv1.WebhookEventType{} },
		"unknown event type": func(e *postierv1.WebhookEndpointSpec) { e.EventTypes = []postierv1.WebhookEventType{"email.lost"} },
		"repeated event type": func(e *postierv1.WebhookEndpointSpec) {
			e.EventTypes = []postierv1.WebhookEventType{"email.bounced", "email.bounced"}
		},
		"bad secret name": func(e *postierv1.WebhookEndpointSpec) { e.SecretName = "Not_A_Name" },
	} {
		endpoint := newEndpoint("bad-" + uuid.NewString()[:8])
		breakIt(&endpoint.Spec)
		if err := s.client.Create(ctx, endpoint); !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// Every event of a message's history can be subscribed to.
	endpoint := newEndpoint("all")
	endpoint.Spec.URL = "https://hooks.acme.example:8443?tenant=acme"
	endpoint.Spec.EventTypes = nil
	for _, status := range domain.AllStatuses() {
		if _, ok := domain.EventType(status).TargetStatus(); ok {
			endpoint.Spec.EventTypes = append(endpoint.Spec.EventTypes, postierv1.WebhookEventType("email."+status))
		}
	}
	s.create(endpoint)
	s.ready(endpoint, endpointConds(endpoint), metav1.ConditionTrue, "Synced")

	for name, change := range map[string]func(*postierv1.WebhookEndpointSpec){
		"projectRef": func(e *postierv1.WebhookEndpointSpec) { e.ProjectRef.Name = "other" },
		"secretName": func(e *postierv1.WebhookEndpointSpec) { e.SecretName = "other" },
	} {
		changed := endpoint.DeepCopy()
		change(&changed.Spec)
		if err := s.client.Update(ctx, changed); !apierrors.IsInvalid(err) {
			t.Errorf("changing %s: %v", name, err)
		}
	}
}
