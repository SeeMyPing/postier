// SPDX-FileCopyrightText: 2026 Nawer Kezal
// SPDX-License-Identifier: AGPL-3.0-only

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// SecretKeySigningSecret is the key of the Secret that holds the signing
// secret of a webhook endpoint.
const SecretKeySigningSecret = "signing-secret"

// WebhookEndpointSpec describes where, and for which events, webhooks are
// sent.
//
// +kubebuilder:validation:XValidation:rule="has(self.secretName) == has(oldSelf.secretName) && (!has(self.secretName) || self.secretName == oldSelf.secretName)",message="secretName is immutable"
type WebhookEndpointSpec struct {
	// ProjectRef is the project whose events are sent.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="projectRef is immutable"
	ProjectRef ProjectReference `json:"projectRef"`

	// URL the webhooks are posted to. HTTPS only, without credentials nor
	// fragment.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https://[^/?#@\s]+([/?][^#\s]*)?$`
	// +kubebuilder:validation:XValidation:rule="isURL(self) && url(self).getHostname() != ''",message="url is not a valid URL"
	URL string `json:"url"`

	// EventTypes lists the events to send.
	// +kubebuilder:validation:MinItems=1
	// +listType=set
	EventTypes []WebhookEventType `json:"eventTypes"`

	// SecretName is the Secret that holds the signing secret, in the
	// namespace of the endpoint, under the key "signing-secret". The operator
	// creates it if it does not exist, and never changes one that does.
	// Defaults to the name of the endpoint.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	SecretName string `json:"secretName,omitempty"`
}

// WebhookEventType is a kind of event an endpoint can subscribe to: "email."
// and the type the event has in the history of its message. Nothing produces
// email.opened and email.clicked until tracking exists.
// +kubebuilder:validation:Enum=email.accepted;email.queued;email.deferred;email.delivered;email.bounced;email.complained;email.expired;email.suppressed;email.rejected;email.canceled;email.opened;email.clicked
type WebhookEventType string

// WebhookEndpointStatus is the observed state of a WebhookEndpoint.
type WebhookEndpointStatus struct {
	// ObservedGeneration is the generation the conditions refer to.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// SecretName is the Secret that holds the signing secret.
	// +optional
	SecretName string `json:"secretName,omitempty"`
}

// WebhookEndpoint subscribes a URL to the events of a project. Deleting the
// resource stops the webhooks, and keeps the record of those already sent.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Project",type=string,JSONPath=`.spec.projectRef.name`
// +kubebuilder:printcolumn:name="URL",type=string,JSONPath=`.spec.url`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type WebhookEndpoint struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   WebhookEndpointSpec   `json:"spec"`
	Status WebhookEndpointStatus `json:"status,omitempty"`
}

// WebhookEndpointList is a list of WebhookEndpoints.
//
// +kubebuilder:object:root=true
type WebhookEndpointList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []WebhookEndpoint `json:"items"`
}
