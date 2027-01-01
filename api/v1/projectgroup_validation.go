package v1

import (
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
