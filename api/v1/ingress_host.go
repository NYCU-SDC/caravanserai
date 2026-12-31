package v1

import "strings"

// ResolveIngressHost returns the hostname the Agent routes. A host containing a
// dot is already complete; a short or empty host is scoped to its Project.
func ResolveIngressHost(host, projectName string) string {
	if strings.Contains(host, ".") {
		return host
	}
	return host + "." + projectName + ".local"
}
