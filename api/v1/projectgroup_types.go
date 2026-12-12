package v1

import "github.com/invopop/jsonschema"

const (
	LabelEnvironment               = "caravanserai.io/environment"
	LabelVariant                   = "caravanserai.io/variant"
	AnnotationGroupResourceVersion = "caravanserai.io/group-resource-version"
)

// ProjectGroupSpec holds shared policy for explicitly referencing Projects.
type ProjectGroupSpec struct {
	// BaseDomain is a lowercase DNS domain without a wildcard or trailing dot.
	BaseDomain string `json:"baseDomain" yaml:"baseDomain" jsonschema:"minLength=1,maxLength=253"`
	// Defaults applies only when a referencing Project omits a policy field.
	Defaults ProjectGroupDefaults `json:"defaults,omitempty" yaml:"defaults,omitempty"`
	// Lifecycle defines expiration policy by environment label.
	Lifecycle ProjectGroupLifecycle `json:"lifecycle,omitempty" yaml:"lifecycle,omitempty"`
}

// ProjectGroupDefaults supplies defaults when a Project is admitted.
type ProjectGroupDefaults struct {
	// IngressScope may be omitted; v1 supports Internal only.
	IngressScope IngressScope `json:"ingressScope,omitempty" yaml:"ingressScope,omitempty"`
}

// ProjectGroupLifecycle maps environment labels to positive time.ParseDuration strings.
type ProjectGroupLifecycle struct {
	// TTLByEnvironment keys match caravanserai.io/environment label values;
	// each value must parse as a strictly positive Go duration, such as 168h.
	TTLByEnvironment map[string]string `json:"ttlByEnvironment,omitempty" yaml:"ttlByEnvironment,omitempty"`
}

// ProjectGroupStatus is empty because Groups have no controller or lifecycle phase.
type ProjectGroupStatus struct{}

// ProjectGroup holds policy; changing it never mutates existing Projects.
type ProjectGroup struct {
	TypeMeta   `json:",inline" yaml:",inline"`
	ObjectMeta `json:"metadata" yaml:"metadata"`
	Spec       ProjectGroupSpec   `json:"spec" yaml:"spec"`
	Status     ProjectGroupStatus `json:"status,omitempty" yaml:"status,omitempty"`
}

// ProjectGroupList is the response to a list request.
type ProjectGroupList struct {
	TypeMeta `json:",inline" yaml:",inline"`
	Items    []ProjectGroup `json:"items" yaml:"items"`
}

// JSONSchemaExtend avoids commas in a pattern being parsed as struct-tag separators.
func (ProjectGroupSpec) JSONSchemaExtend(schema *jsonschema.Schema) {
	domain, _ := schema.Properties.Get("baseDomain")
	domain.Pattern = projectGroupDomainPattern
}
