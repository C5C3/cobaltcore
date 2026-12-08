// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package validation

import (
	"fmt"
	"reflect"
	"slices"

	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/c5c3/cobaltcore/internal/common/config"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// Image checks a required image reference. It repeats, in the webhook layer,
// what the +kubebuilder:validation markers and the XValidation rule on
// commonv1.ImageSpec already enforce, so the invariant still holds where a
// schema-layer check is bypassed.
func Image(fldPath *field.Path, image commonv1.ImageSpec) field.ErrorList {
	var errs field.ErrorList
	if image.Repository == "" {
		errs = append(errs, field.Required(fldPath.Child("repository"), "repository must be set"))
	}
	return append(errs, ImageTagOrDigest(fldPath, image)...)
}

// ImageTagOrDigest is the tag-or-digest half of Image, for the kinds that leave
// the repository to the MinLength marker.
func ImageTagOrDigest(fldPath *field.Path, image commonv1.ImageSpec) field.ErrorList {
	if image.Tag != "" || image.Digest != "" {
		return nil
	}
	return field.ErrorList{field.Invalid(fldPath, image, "at least one of image.tag or image.digest must be set")}
}

// ExtraConfigShape rejects the spec.extraConfig shapes that reach the rendered
// INI file as something other than one option: an empty section name or an empty
// option key so the file never carries a nameless [<section>] or a bare
// "= value" line, a newline or carriage return anywhere in a section name, a key
// or a value, and an override of a Rejected owned key.
//
// extraConfig is a preserve-unknown-fields map, so CEL cannot constrain its
// keys: the webhook is the sole admission-time gate for all of it. The
// control-character rule matters because the INI renderer writes each part
// verbatim ("[%s]" for the section, "%s = %s" per option), so such a character
// injects arbitrary additional config lines, smuggling a whole [section]/key past
// the (section, key)-name-keyed ownership (FindOwnedOverrides) and catalog
// (FindUnknownOptions) gates, which inspect map structure only and never look
// inside a value.
//
// The Rejected owned keys are the ones honoring the override would already have
// damaged by the time the ExtraConfigHealthy condition could surface it: each is
// either a credential the rendering would copy into the config Secret every pod
// mounts, a connection string or address that points a process somewhere the
// operator did not provision, or a switch that selects a security control.
// registry selects the kind's own list. A Rejected key that carried already
// holds with the same value is admitted; nil admits none.
func ExtraConfigShape(
	specPath *field.Path, extraConfig, carried map[string]map[string]string, registry []config.OwnedKey,
) field.ErrorList {
	var errs field.ErrorList
	extraConfigPath := specPath.Child("extraConfig")

	for section, opts := range extraConfig {
		if section == "" {
			errs = append(errs, field.Invalid(extraConfigPath, section, "extraConfig section name must not be empty"))
			continue
		}
		if HasControlChars(section) {
			errs = append(errs, field.Invalid(extraConfigPath, section,
				"extraConfig section name must not contain a newline or carriage return"))
			continue
		}
		for key, value := range opts {
			if key == "" {
				errs = append(errs, field.Invalid(extraConfigPath.Key(section), key, "extraConfig key must not be empty"))
				continue
			}
			if HasControlChars(key) || HasControlChars(value) {
				errs = append(errs, field.Invalid(extraConfigPath.Key(section).Key(key), key,
					"extraConfig key and value must not contain a newline or carriage return: "+
						"the rendered INI writes them verbatim, so a newline injects arbitrary config lines"))
			}
		}
	}

	for _, e := range registry {
		value, ok := extraConfig[e.Section][e.Key]
		if !e.Rejected || !ok {
			continue
		}
		if stored, held := carried[e.Section][e.Key]; held && stored == value {
			continue
		}
		msg := fmt.Sprintf("%s is managed via %s and must not be set in extraConfig", e.Key, e.OwnedBy)
		if e.Impact != "" {
			msg += fmt.Sprintf(" (%s)", e.Impact)
		}
		errs = append(errs, field.Forbidden(extraConfigPath.Key(e.Section).Key(e.Key), msg))
	}
	return errs
}

// ExtraConfigCatalogInputsChanged reports whether anything the extraConfig
// option-catalog check depends on differs between the old and the new revision:
// the extraConfig map itself, or the openStackRelease that selects the release
// catalog. ValidateUpdate gates the catalog re-validation on this so a CR whose
// extraConfig went stale-invalid is not rejected by an otherwise-unrelated
// update.
func ExtraConfigCatalogInputsChanged(
	oldRelease, newRelease string, oldExtraConfig, newExtraConfig map[string]map[string]string,
) bool {
	return oldRelease != newRelease || !reflect.DeepEqual(oldExtraConfig, newExtraConfig)
}

// logLevels is the oslo.log level set spec.logging accepts, for the root logger
// and for every named logger in spec.logging.perLoggerLevels.
var logLevels = []string{"DEBUG", "INFO", "WARNING", "ERROR", "CRITICAL"}

// Logging is the defense-in-depth twin of the CRD enum markers on
// LoggingSpec.Format / .Level, plus the per-logger checks that have no schema
// counterpart: map values cannot be expressed as a CRD enum on
// additionalProperties, and a logger name renders into the [DEFAULT]
// default_log_levels CSV, which the INI renderer writes verbatim, so a newline in
// it injects arbitrary config lines the same way an extraConfig key would.
//
// configFile names the file the values are rendered into, so the message points
// at the file the kind under validation actually writes. A nil block carries
// nothing to validate.
func Logging(fldPath *field.Path, logging *commonv1.LoggingSpec, configFile string) field.ErrorList {
	if logging == nil {
		return nil
	}
	var errs field.ErrorList
	if logging.Format != "" && logging.Format != "text" && logging.Format != "json" {
		errs = append(errs, field.NotSupported(fldPath.Child("format"), logging.Format, []string{"text", "json"}))
	}
	if logging.Level != "" && !slices.Contains(logLevels, logging.Level) {
		errs = append(errs, field.NotSupported(fldPath.Child("level"), logging.Level, logLevels))
	}

	perLoggerPath := fldPath.Child("perLoggerLevels")
	for name, lvl := range logging.PerLoggerLevels {
		switch {
		case name == "":
			errs = append(errs, field.Invalid(perLoggerPath, name, "logger name must not be empty"))
		case HasControlChars(name):
			errs = append(errs, field.Invalid(perLoggerPath, name,
				"logger name must not contain a newline or carriage return: it is rendered "+
					"verbatim into "+configFile+", so a newline injects arbitrary config lines"))
		case !slices.Contains(logLevels, lvl):
			errs = append(errs, field.Invalid(perLoggerPath.Key(name), lvl,
				"level must be one of DEBUG, INFO, WARNING, ERROR, CRITICAL"))
		}
	}
	return errs
}
