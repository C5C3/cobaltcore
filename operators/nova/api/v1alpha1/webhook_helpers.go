// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/c5c3/cobaltcore/internal/common/config"
)

// validateExtraConfigOptions validates the option names in extraConfig against
// the option catalog embedded for the release named by openStackRelease, through
// the shared config.OptionCatalog.ValidateOverrides diagnostics.
//
// It fails open: when openStackRelease cannot be resolved to an embedded catalog
// it returns exactly one warning and no errors, so a value that does not name a
// release or a build that ships no catalog for the release never blocks
// admission. registry carries the kind's owned keys, which are exempt from the
// scan so an operator-owned key never doubles as an unknown option. That
// exemption is what keeps the keystoneauth credentials out of the scan, since
// keystonemiddleware and the auth plugins register them at runtime and no
// catalog enumerates them. Every remaining unknown option or unknown section
// becomes a field error, and every deprecated-but-accepted option a warning
// naming its replacement.
func validateExtraConfigOptions(
	specPath *field.Path,
	openStackRelease string,
	extraConfig map[string]map[string]string,
	registry []config.OwnedKey,
) (admission.Warnings, field.ErrorList) {
	if len(extraConfig) == 0 {
		return nil, nil
	}
	catalog, _ := OptionCatalogForRelease(openStackRelease)
	return catalog.ValidateOverrides(specPath.Child("extraConfig"), extraConfig, openStackRelease,
		config.CatalogExemptions{Keys: config.KeyExemptionsFromRegistry(registry)}, "")
}
