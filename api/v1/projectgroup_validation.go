package v1

import (
	"errors"
	"fmt"
	"regexp"
	"time"
)

const projectGroupDomainPattern = `^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`

var projectGroupDomainRegexp = regexp.MustCompile(projectGroupDomainPattern)

// ValidDomain reports whether domain is a lowercase DNS domain.
func ValidDomain(domain string) bool {
	return len(domain) <= 253 && projectGroupDomainRegexp.MatchString(domain)
}

// ValidateProjectGroupSpec rejects policy that cannot produce valid hostnames or TTLs.
func ValidateProjectGroupSpec(spec ProjectGroupSpec) error {
	if spec.BaseDomain == "" || len(spec.BaseDomain) > 253 {
		return fmt.Errorf("spec.baseDomain must contain between 1 and 253 characters")
	}
	if !ValidDomain(spec.BaseDomain) {
		return fmt.Errorf("spec.baseDomain must be a lowercase DNS domain with labels of 1 to 63 characters")
	}
	switch spec.Defaults.IngressScope {
	case "", IngressScopeInternal:
	default:
		return fmt.Errorf("spec.defaults.ingressScope must be Internal")
	}
	for environment, ttl := range spec.Lifecycle.TTLByEnvironment {
		duration, err := time.ParseDuration(ttl)
		if err != nil || duration <= 0 {
			return fmt.Errorf("spec.lifecycle.ttlByEnvironment[%q] must be a positive duration", environment)
		}
	}
	return nil
}

// ErrInvalidProjectGroup identifies a policy or immutable membership violation.
var ErrInvalidProjectGroup = errors.New("invalid ProjectGroup")

// CheckProjectGroupIdentity prevents an update from changing hostname identity.
// Ungrouped Projects may still change their environment and variant labels.
func CheckProjectGroupIdentity(current, next *Project) error {
	if current.Spec.GroupRef == "" && next.Spec.GroupRef == "" {
		return nil
	}
	if current.Spec.GroupRef != next.Spec.GroupRef {
		return fmt.Errorf("%w: spec.groupRef cannot be added, removed or changed after creation", ErrInvalidProjectGroup)
	}
	for _, key := range []string{LabelEnvironment, LabelVariant} {
		oldValue, oldSet := current.Labels[key]
		newValue, newSet := next.Labels[key]
		if oldValue != newValue || oldSet != newSet {
			return fmt.Errorf("%w: metadata.labels[%q] cannot change after creation", ErrInvalidProjectGroup, key)
		}
	}
	return nil
}
