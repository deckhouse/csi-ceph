/*
Copyright 2026 Flant JSC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package conversion

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// deprecatedStatus is status.phase and status.reason of v1alpha1.
type deprecatedStatus struct {
	Phase  *string `json:"phase,omitempty"`
	Reason *string `json:"reason,omitempty"`
}

// preservedStatus is a deprecatedStatus the Ready condition does not give:
// status written by a release without conditions, for one. DerivedFrom ties it
// to that condition, so a status written through v1alpha2 replaces it.
type preservedStatus struct {
	deprecatedStatus
	DerivedFrom string `json:"derivedFrom"`
}

// derivedStatus follows phaseFromReady and the status writers of
// pkg/controller: Created while Ready is True, Failed while it is False, no
// phase otherwise, and the message of Ready as the reason.
func derivedStatus(status map[string]any) deprecatedStatus {
	conditions, _ := status["conditions"].([]any)
	for _, raw := range conditions {
		condition, _ := raw.(map[string]any)
		if condition["type"] != "Ready" {
			continue
		}
		var derived deprecatedStatus
		switch condition["status"] {
		case "True":
			phase := "Created"
			derived.Phase = &phase
		case "False":
			phase := "Failed"
			derived.Phase = &phase
		}
		if message, _ := condition["message"].(string); message != "" {
			derived.Reason = &message
		}
		return derived
	}
	return deprecatedStatus{}
}

func (s deprecatedStatus) equal(other deprecatedStatus) bool {
	same := func(a, b *string) bool {
		return (a == nil) == (b == nil) && (a == nil || *a == *b)
	}
	return same(s.Phase, other.Phase) && same(s.Reason, other.Reason)
}

func (s deprecatedStatus) digest() string {
	raw, _ := json.Marshal(s)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// statusUp drops the deprecated fields. A value the Ready condition does not
// give goes to an annotation, unless secret is a part of it: annotations are
// not masked for a caller without access to the sensitive subresource.
func statusUp(fields map[string]any, annotations map[string]string, secret string) error {
	status, ok := fields["status"].(map[string]any)
	if !ok {
		return nil
	}
	stored := deprecatedStatus{
		Phase:  optionalString(status, "phase"),
		Reason: optionalString(status, "reason"),
	}
	delete(status, "phase")
	delete(status, "reason")
	derived := derivedStatus(status)
	if stored.equal(derived) {
		return nil
	}
	if err := encodeAnnotation(annotations, legacyStatus, preservedStatus{
		deprecatedStatus: stored, DerivedFrom: derived.digest(),
	}); err != nil {
		return err
	}
	if secret == "" {
		return nil
	}
	for _, text := range []*string{stored.Phase, stored.Reason} {
		if text != nil && strings.Contains(*text, secret) {
			delete(annotations, legacyStatus)
		}
	}
	// The handler fails the review when it finds the secret in the key or in
	// the encoded value.
	if strings.Contains(legacyStatus, secret) || strings.Contains(annotations[legacyStatus], secret) {
		delete(annotations, legacyStatus)
	}
	return nil
}

func statusDown(fields map[string]any, annotations map[string]string) {
	status, ok := fields["status"].(map[string]any)
	if !ok {
		return
	}
	values := derivedStatus(status)
	var preserved preservedStatus
	if decodeAnnotation(annotations, legacyStatus, &preserved) && preserved.DerivedFrom == values.digest() {
		values = preserved.deprecatedStatus
	}
	delete(status, "phase")
	delete(status, "reason")
	setOptionalString(status, "phase", values.Phase)
	setOptionalString(status, "reason", values.Reason)
}
