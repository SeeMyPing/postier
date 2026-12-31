// SPDX-FileCopyrightText: 2026 Nawer Kezal
// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	postierv1 "github.com/SeeMyPing/postier/api/v1alpha1"
	"github.com/SeeMyPing/postier/internal/domain"
	"github.com/SeeMyPing/postier/internal/store/sqlcgen"
)

// WebhookEndpointReconciler mirrors webhook endpoints into the database, and
// makes sure each has a signing secret.
//
// The secret lives in a Secret next to the resource, for the receiver to
// mount. Unlike an API key, it gives no access to Postier: it may be the
// tenant's own, put there beforehand, and the operator then uses it as is.
type WebhookEndpointReconciler struct {
	*Config
}

// errInvalidSecret: the Secret is there, without a usable signing secret.
var errInvalidSecret = errors.New("no valid signing secret")

// Reconcile implements reconcile.Reconciler.
func (r *WebhookEndpointReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var endpoint postierv1.WebhookEndpoint
	if err := r.Client.Get(ctx, req.NamespacedName, &endpoint); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !endpoint.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(&endpoint, Finalizer) {
			// Stop the webhooks first, then let go.
			if err := r.DB.Q().RetireWebhookEndpoint(ctx, string(endpoint.UID)); err != nil {
				return ctrl.Result{}, fmt.Errorf("retire: %w", err)
			}
			controllerutil.RemoveFinalizer(&endpoint, Finalizer)
			return ctrl.Result{}, r.Client.Update(ctx, &endpoint)
		}
		return ctrl.Result{}, nil
	}
	if controllerutil.AddFinalizer(&endpoint, Finalizer) {
		if err := r.Client.Update(ctx, &endpoint); err != nil {
			return ctrl.Result{}, err
		}
	}

	result, err := r.reconcile(ctx, &endpoint)
	endpoint.Status.ObservedGeneration = endpoint.Generation
	if uerr := r.Client.Status().Update(ctx, &endpoint); uerr != nil && err == nil {
		err = uerr
	}
	return result, err
}

func (r *WebhookEndpointReconciler) reconcile(ctx context.Context, endpoint *postierv1.WebhookEndpoint) (ctrl.Result, error) {
	notReady := func(reason, message string) {
		setCondition(&endpoint.Status.Conditions, endpoint.Generation, postierv1.ConditionReady,
			metav1.ConditionFalse, reason, message)
	}

	ids, err := r.resolveProject(ctx, endpoint.Namespace, endpoint.Spec.ProjectRef.Name)
	if errors.Is(err, errProjectNotReady) {
		notReady("ProjectNotReady", fmt.Sprintf("project %q does not exist yet", endpoint.Spec.ProjectRef.Name))
		return ctrl.Result{RequeueAfter: retryDependency}, nil
	}
	if err != nil {
		notReady("SyncFailed", "could not read the project")
		return ctrl.Result{}, err
	}

	secretName := endpoint.Spec.SecretName
	if secretName == "" {
		secretName = endpoint.Name
	}
	endpoint.Status.SecretName = secretName
	owned, err := r.ensureSecret(ctx, endpoint, secretName)
	if errors.Is(err, errInvalidSecret) {
		notReady("SecretInvalid", fmt.Sprintf("Secret %q, key %q: %v",
			secretName, postierv1.SecretKeySigningSecret, domain.ErrBadWebhookSecret))
		return ctrl.Result{RequeueAfter: retryDependency}, nil
	}
	if err != nil {
		notReady("SecretFailed", "could not read or create the Secret holding the signing secret")
		return ctrl.Result{}, err
	}

	eventTypes := make([]string, len(endpoint.Spec.EventTypes))
	for i, t := range endpoint.Spec.EventTypes {
		eventTypes[i] = string(t)
	}
	err = r.DB.Q().UpsertWebhookEndpoint(ctx, sqlcgen.UpsertWebhookEndpointParams{
		ID: domain.NewID(), TenantID: ids.TenantID, ProjectID: ids.ProjectID,
		Name: endpoint.Namespace + "/" + endpoint.Name, Url: endpoint.Spec.URL,
		EventTypes: eventTypes, ExternalID: string(endpoint.UID),
	})
	if err != nil {
		notReady("SyncFailed", "could not write the endpoint to the database")
		return ctrl.Result{}, err
	}

	setCondition(&endpoint.Status.Conditions, endpoint.Generation, postierv1.ConditionReady,
		metav1.ConditionTrue, "Synced", fmt.Sprintf("the endpoint is registered; its signing secret is in Secret %q", secretName))
	if !owned {
		return ctrl.Result{RequeueAfter: recheckSecret}, nil
	}
	return ctrl.Result{}, nil
}

// ensureSecret checks the signing secret of an endpoint, and creates it if
// the Secret does not exist. A Secret that exists is never written to,
// whoever made it: receivers verify signatures with what it holds. owned
// says whether it belongs to the endpoint, and so is watched.
func (r *WebhookEndpointReconciler) ensureSecret(ctx context.Context, endpoint *postierv1.WebhookEndpoint, name string) (owned bool, err error) {
	var secret corev1.Secret
	// Not through the cache, which hides the Secrets of the tenant.
	err = r.APIReader.Get(ctx, types.NamespacedName{Namespace: endpoint.Namespace, Name: name}, &secret)
	if err == nil {
		if _, perr := domain.ParseWebhookSecret(string(secret.Data[postierv1.SecretKeySigningSecret])); perr != nil {
			return false, errInvalidSecret
		}
		return metav1.IsControlledBy(&secret, endpoint), nil
	}
	if !apierrors.IsNotFound(err) {
		return false, err
	}

	secret = corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: endpoint.Namespace, Name: name,
			Labels: map[string]string{"app.kubernetes.io/managed-by": "postier"},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{postierv1.SecretKeySigningSecret: []byte(domain.NewWebhookSecret())},
	}
	// Owned by the endpoint: deleted with it by garbage collection.
	if err := controllerutil.SetControllerReference(endpoint, &secret, r.Client.Scheme()); err != nil {
		return false, err
	}
	// If someone created it meanwhile, this fails and the retry reads theirs.
	return true, r.Client.Create(ctx, &secret)
}

// SetupWithManager registers the reconciler. It also watches the Secrets it
// owns: deleting one issues a new signing secret.
func (r *WebhookEndpointReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&postierv1.WebhookEndpoint{}).
		Owns(&corev1.Secret{}).
		Complete(r)
}
