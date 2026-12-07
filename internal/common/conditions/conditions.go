// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package conditions

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Observation classifies a condition against the generation of the object
// that carries it, so a consumer can tell a verdict about the current spec from
// one that predates it.
type Observation string

// The observations Observe reports. A Stale condition was written for another
// generation and, whatever its status, says nothing about the current spec;
// Unknown, False and True carry the status of a current one.
const (
	ObservationMissing Observation = "Missing"
	ObservationStale   Observation = "Stale"
	ObservationUnknown Observation = "Unknown"
	ObservationFalse   Observation = "False"
	ObservationTrue    Observation = "True"
)

// SetCondition upserts condition into conditions, delegating to
// meta.SetStatusCondition which enforces the Kubernetes API conventions
// (non-empty Reason, non-negative ObservedGeneration).
func SetCondition(conditions *[]metav1.Condition, condition metav1.Condition) {
	meta.SetStatusCondition(conditions, condition)
}

// GetCondition returns the condition with the given type, or nil if absent.
func GetCondition(conditions []metav1.Condition, conditionType string) *metav1.Condition {
	return meta.FindStatusCondition(conditions, conditionType)
}

// IsReady returns true if a "Ready" condition exists with status True.
func IsReady(conditions []metav1.Condition) bool {
	c := meta.FindStatusCondition(conditions, "Ready")
	return c != nil && c.Status == metav1.ConditionTrue
}

// AllTrue returns true if all specified condition types exist and have status True.
// Returns true for an empty types list (vacuous truth).
func AllTrue(conditions []metav1.Condition, types ...string) bool {
	for _, ct := range types {
		c := meta.FindStatusCondition(conditions, ct)
		if c == nil || c.Status != metav1.ConditionTrue {
			return false
		}
	}
	return true
}

// Observe classifies the condition of the given type against generation, the
// metadata.generation of the object that carries conditions. A condition whose
// observedGeneration differs from generation is Stale whatever its status; an
// unstamped condition (observedGeneration 0) is therefore Stale on any object
// the API server has persisted.
func Observe(conditions []metav1.Condition, conditionType string, generation int64) Observation {
	c := meta.FindStatusCondition(conditions, conditionType)
	switch {
	case c == nil:
		return ObservationMissing
	case c.ObservedGeneration != generation:
		return ObservationStale
	case c.Status == metav1.ConditionTrue:
		return ObservationTrue
	case c.Status == metav1.ConditionFalse:
		return ObservationFalse
	default:
		return ObservationUnknown
	}
}

// IsTrueAt reports whether the condition of the given type is True and was
// observed at generation.
func IsTrueAt(conditions []metav1.Condition, conditionType string, generation int64) bool {
	return Observe(conditions, conditionType, generation) == ObservationTrue
}

// IsReadyAt reports whether the "Ready" condition is True and was observed at
// generation. It is the generation-aware form of IsReady.
func IsReadyAt(conditions []metav1.Condition, generation int64) bool {
	return IsTrueAt(conditions, "Ready", generation)
}
