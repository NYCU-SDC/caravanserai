package v1

import "time"

// APITokenKind says what a token identifies: a Node's Agent, a person or a CI
// pipeline (ADR-0031, ADR-0038).
type APITokenKind string

const (
	// APITokenKindNode identifies a Node's Agent. The token's name is the Node
	// name.
	APITokenKindNode APITokenKind = "node"
	// APITokenKindUser identifies a person. Every user is an admin until
	// roles land (ADR-0031).
	APITokenKindUser APITokenKind = "user"
	// APITokenKindCI identifies a CI pipeline. It may only deploy, read and
	// delete the Projects of one ProjectGroup.
	APITokenKindCI APITokenKind = "ci"
)

// Valid reports whether k is a known token kind.
func (k APITokenKind) Valid() bool {
	return k == APITokenKindNode || k == APITokenKindUser || k == APITokenKindCI
}

// APIToken describes an issued token. The token itself is shown once, when it
// is created, and only its hash is stored.
type APIToken struct {
	ID   int64        `json:"id"                  yaml:"id"`
	Kind APITokenKind `json:"kind"                yaml:"kind"`
	Name string       `json:"name"                yaml:"name"`
	// ProjectGroup is the one Group a CI token may act on. Empty for the other
	// kinds. The Group is in the default namespace, the only one there is; the
	// token needs a namespace of its own once others open (ADR-0008).
	ProjectGroup string     `json:"projectGroup,omitempty" yaml:"projectGroup,omitempty"`
	CreatedBy    string     `json:"createdBy"           yaml:"createdBy"`
	CreatedAt    time.Time  `json:"createdAt"           yaml:"createdAt"`
	RevokedAt    *time.Time `json:"revokedAt,omitempty" yaml:"revokedAt,omitempty"`
}

// APITokenRequest is the body of POST /api/v1/tokens.
type APITokenRequest struct {
	Kind APITokenKind `json:"kind" yaml:"kind"`
	Name string       `json:"name" yaml:"name"`
	// ProjectGroup is required for a CI token and refused for the others.
	ProjectGroup string `json:"projectGroup,omitempty" yaml:"projectGroup,omitempty"`
}

// APITokenCreated is the response to POST /api/v1/tokens. Token is not
// retrievable again.
type APITokenCreated struct {
	APIToken `json:",inline" yaml:",inline"`
	Token    string `json:"token" yaml:"token"`
}

// NodeJoinToken describes a one-time token that enrols an Agent as one Node
// (CARA-138). The Agent trades it for a Node token; it works once, and not
// after ExpiresAt.
type NodeJoinToken struct {
	ID        int64      `json:"id"                  yaml:"id"`
	NodeName  string     `json:"nodeName"            yaml:"nodeName"`
	CreatedBy string     `json:"createdBy"           yaml:"createdBy"`
	CreatedAt time.Time  `json:"createdAt"           yaml:"createdAt"`
	ExpiresAt time.Time  `json:"expiresAt"           yaml:"expiresAt"`
	UsedAt    *time.Time `json:"usedAt,omitempty"    yaml:"usedAt,omitempty"`
	RevokedAt *time.Time `json:"revokedAt,omitempty" yaml:"revokedAt,omitempty"`
}

// NodeJoinTokenRequest is the body of POST /api/v1/nodes/{name}/join-tokens.
// TTL is a Go duration such as "1h"; empty means the server default.
type NodeJoinTokenRequest struct {
	TTL string `json:"ttl,omitempty" yaml:"ttl,omitempty"`
}

// NodeJoinTokenCreated is the response to POST /api/v1/nodes/{name}/join-tokens.
// Token is not retrievable again.
type NodeJoinTokenCreated struct {
	NodeJoinToken `json:",inline" yaml:",inline"`
	Token         string `json:"token" yaml:"token"`
}

// NodeJoinRequest is the optional body of POST /api/v1/nodes/{name}/join.
type NodeJoinRequest struct {
	// WithSettings also asks for what the Node needs to run: its overlay key
	// and object store. "cara-agent join" sets it; an Agent that trades
	// JOIN_TOKEN_FILE itself has its settings already.
	WithSettings bool `json:"withSettings,omitempty" yaml:"withSettings,omitempty"`
}

// NodeJoined is the response to POST /api/v1/nodes/{name}/join: the Node token
// the Agent uses from then on, and the settings a NodeJoinRequest asked for.
// Each setting is nil when cara-server has none to give.
type NodeJoined struct {
	APIToken    `json:",inline" yaml:",inline"`
	Token       string           `json:"token" yaml:"token"`
	Overlay     *NodeOverlay     `json:"overlay,omitempty" yaml:"overlay,omitempty"`
	ObjectStore *NodeObjectStore `json:"objectStore,omitempty" yaml:"objectStore,omitempty"`
}

// NodeOverlay is how a joining Node gets onto the Headscale overlay. PreauthKey
// works once, for that Node, and only for some minutes.
type NodeOverlay struct {
	HeadscaleURL string `json:"headscaleURL" yaml:"headscaleURL"`
	PreauthKey   string `json:"preauthKey" yaml:"preauthKey"`
}

// NodeObjectStore is the object store a Node keeps Managed volume backups in.
type NodeObjectStore struct {
	Endpoint  string `json:"endpoint" yaml:"endpoint"`
	Bucket    string `json:"bucket" yaml:"bucket"`
	Region    string `json:"region,omitempty" yaml:"region,omitempty"`
	AccessKey string `json:"accessKey" yaml:"accessKey"`
	SecretKey string `json:"secretKey" yaml:"secretKey"`
	// CACert is the PEM certificate of a private CA the endpoint uses.
	CACert string `json:"caCert,omitempty" yaml:"caCert,omitempty"`
}

// NodeTokensRevoked is the response to DELETE /api/v1/nodes/{name}/tokens.
type NodeTokensRevoked struct {
	NodeTokens int `json:"nodeTokens" yaml:"nodeTokens"`
	JoinTokens int `json:"joinTokens" yaml:"joinTokens"`
}

// AgentSigningKey is the response of GET /api/v1/agent-signing-key: the
// Ed25519 public key, base64, that an Agent checks cara-server's requests
// with (CARA-139).
type AgentSigningKey struct {
	PublicKey string `json:"publicKey"`
}
