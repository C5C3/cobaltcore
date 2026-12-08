// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"fmt"

	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/c5c3/cobaltcore/internal/common/config"
	"github.com/c5c3/cobaltcore/internal/common/release"
)

// carriedOver reports whether the stored extraConfig already held section/key
// with this same value.
func carriedOver(carried map[string]map[string]string, section, key, value string) bool {
	stored, ok := carried[section][key]
	return ok && stored == value
}

// carriedRejectedKeyWarnings reports every Rejected key validateExtraConfigShape
// let through because the update carried it over unchanged, so the override
// stays visible to whoever applies the object while the object stays updatable.
func carriedRejectedKeyWarnings(
	specPath *field.Path, extraConfig, carried map[string]map[string]string, registry []config.OwnedKey,
) admission.Warnings {
	var warnings admission.Warnings
	for _, e := range registry {
		value, ok := extraConfig[e.Section][e.Key]
		if !e.Rejected || !ok || !carriedOver(carried, e.Section, e.Key, value) {
			continue
		}
		warnings = append(warnings, fmt.Sprintf("%s: %s is managed via %s and is no longer accepted in "+
			"extraConfig; the value this object was admitted with is kept so the object stays updatable, but "+
			"a new or changed value is rejected, so move it to %s and remove the override",
			specPath.Child("extraConfig").Key(e.Section).Key(e.Key), e.Key, e.OwnedBy, e.OwnedBy))
	}
	return warnings
}

// validateExtraConfigOptions validates the option names in extraConfig against
// the option catalog embedded for the release named by openStackRelease. Both
// kinds share it: the catalog is the flat union of neutron.conf, ml2_conf.ini and
// neutron_ovn_metadata_agent.ini, so the same catalog judges both files.
//
// It fails open: when openStackRelease cannot be resolved to an embedded catalog
// it returns exactly one warning and no errors, so a value that does not name a
// release or a build that ships no catalog for the release never blocks
// admission. registry carries the kind's owned keys, which are exempt from the
// scan so an operator-owned key never doubles as an unknown option. Every
// remaining unknown option or unknown section becomes a field error; every
// deprecated-but-accepted option becomes a warning naming its replacement. The
// diagnostics come from the shared config.OptionCatalog.ValidateOverrides;
// neutron supplies only the owned-key exemptions and no section hint.
func validateExtraConfigOptions(
	specPath *field.Path,
	openStackRelease string,
	extraConfig map[string]map[string]string,
	registry []config.OwnedKey,
) (admission.Warnings, field.ErrorList) {
	catalog, _ := OptionCatalogForRelease(openStackRelease)
	return catalog.ValidateOverrides(specPath.Child("extraConfig"), extraConfig, openStackRelease,
		config.CatalogExemptions{Keys: config.KeyExemptionsFromRegistry(registry)}, "")
}

// ValidateBGPRelease rejects a BGP block on a release before BGPFirstRelease,
// with a Forbidden on fldPath that names the first release and the one found.
// The NeutronMetadataAgent webhook runs it on its own spec.bgp, and ValidateBGP
// on the bgp block of a Neutron or of a ControlPlane's spec.services.neutron,
// so the three messages agree. A release that does not parse is left to the
// rules of spec.openStackRelease.
func ValidateBGPRelease(fldPath *field.Path, openStackRelease string) field.ErrorList {
	rel, err := release.ParseRelease(openStackRelease)
	if err != nil || rel.AtLeast(BGPFirstRelease.Year, BGPFirstRelease.Minor) {
		return nil
	}
	return field.ErrorList{field.Forbidden(fldPath, fmt.Sprintf(
		"the ovn-bgp service plugin and agent extension exist from OpenStack %s on; spec.openStackRelease is %s",
		BGPFirstRelease.Raw, openStackRelease))}
}
