package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	v1 "NYCU-SDC/caravanserai/api/v1"
)

// Client communicates with cara-server on behalf of the CLI.
type Client struct {
	BaseURL    string
	HTTPClient *http.Client
}

// TokenEnv names the environment variable caractl reads its bearer token from
// (ADR-0031). It is not a flag, to keep the token out of process listings.
const TokenEnv = "CARA_TOKEN"

// NewClient returns a Client pointed at the given server address, presenting
// the token in CARA_TOKEN when it is set.
func NewClient(serverURL string) *Client {
	return NewClientWithToken(serverURL, os.Getenv(TokenEnv))
}

// NewClientWithToken returns a Client presenting token on every request. An
// empty token sends none, and cara-server answers 401.
func NewClientWithToken(serverURL, token string) *Client {
	c := &Client{BaseURL: serverURL, HTTPClient: &http.Client{}}
	if token != "" {
		c.HTTPClient.Transport = bearerTransport{token: token, base: http.DefaultTransport}
	}
	return c
}

// bearerTransport adds a bearer token to every request it sends.
type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (t bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(r)
}

// GetNodes fetches all nodes from the server.
func (c *Client) GetNodes(ctx context.Context) (v1.NodeList, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/v1/nodes", nil)
	if err != nil {
		return v1.NodeList{}, fmt.Errorf("build request: %w", err)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return v1.NodeList{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if err := checkStatus(resp); err != nil {
		return v1.NodeList{}, err
	}

	var list v1.NodeList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return v1.NodeList{}, fmt.Errorf("decode response: %w", err)
	}
	return list, nil
}

// GetNode fetches a single node by name.
func (c *Client) GetNode(ctx context.Context, name string) (v1.Node, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/v1/nodes/"+name, nil)
	if err != nil {
		return v1.Node{}, fmt.Errorf("build request: %w", err)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return v1.Node{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if err := checkStatus(resp); err != nil {
		return v1.Node{}, err
	}

	var node v1.Node
	if err := json.NewDecoder(resp.Body).Decode(&node); err != nil {
		return v1.Node{}, fmt.Errorf("decode response: %w", err)
	}
	return node, nil
}

// UpdateNode replaces a node's spec, labels and annotations with those of
// node and returns the stored result.
func (c *Client) UpdateNode(ctx context.Context, node v1.Node) (v1.Node, error) {
	raw, err := json.Marshal(node)
	if err != nil {
		return v1.Node{}, fmt.Errorf("encode request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.BaseURL+"/api/v1/nodes/"+node.Name,
		bytes.NewReader(raw))
	if err != nil {
		return v1.Node{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return v1.Node{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if err := checkStatus(resp); err != nil {
		return v1.Node{}, err
	}

	var updated v1.Node
	if err := json.NewDecoder(resp.Body).Decode(&updated); err != nil {
		return v1.Node{}, fmt.Errorf("decode response: %w", err)
	}
	return updated, nil
}

// DeleteNode removes a node by name.
func (c *Client) DeleteNode(ctx context.Context, name string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.BaseURL+"/api/v1/nodes/"+name, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	return checkStatus(resp)
}

// CreateOverlayPreAuthKey asks the server to issue a Headscale pre-auth key for
// the given Cara node. The returned key is secret and shown to the operator
// once.
func (c *Client) CreateOverlayPreAuthKey(ctx context.Context, node, ttl string) (v1.PreAuthKeyResponse, error) {
	body, err := json.Marshal(v1.CreatePreAuthKeyRequest{Node: node, TTL: ttl})
	if err != nil {
		return v1.PreAuthKeyResponse{}, fmt.Errorf("encode request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL+"/api/v1/overlay/preauth-keys", bytes.NewReader(body))
	if err != nil {
		return v1.PreAuthKeyResponse{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return v1.PreAuthKeyResponse{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if err := checkStatus(resp); err != nil {
		return v1.PreAuthKeyResponse{}, err
	}

	var out v1.PreAuthKeyResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return v1.PreAuthKeyResponse{}, fmt.Errorf("decode response: %w", err)
	}
	return out, nil
}

// ListOverlayNodes returns the overlay nodes Headscale knows about.
func (c *Client) ListOverlayNodes(ctx context.Context) (v1.OverlayNodeList, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/v1/overlay/nodes", nil)
	if err != nil {
		return v1.OverlayNodeList{}, fmt.Errorf("build request: %w", err)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return v1.OverlayNodeList{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if err := checkStatus(resp); err != nil {
		return v1.OverlayNodeList{}, err
	}

	var list v1.OverlayNodeList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return v1.OverlayNodeList{}, fmt.Errorf("decode response: %w", err)
	}
	return list, nil
}

// RevokeOverlayNode removes a node from Headscale and the Cara node store. The
// returned response reports drift when only one side could be removed.
func (c *Client) RevokeOverlayNode(ctx context.Context, name string) (v1.RevokeNodeResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.BaseURL+"/api/v1/overlay/nodes/"+name, nil)
	if err != nil {
		return v1.RevokeNodeResponse{}, fmt.Errorf("build request: %w", err)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return v1.RevokeNodeResponse{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if err := checkStatus(resp); err != nil {
		return v1.RevokeNodeResponse{}, err
	}

	var out v1.RevokeNodeResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return v1.RevokeNodeResponse{}, fmt.Errorf("decode response: %w", err)
	}
	return out, nil
}

// ApplyResult wraps the resource returned by an apply operation together with
// whether it was newly created or updated (configured).
type ApplyResult struct {
	Resource any
	Created  bool // true = POST created; false = PUT updated
}

// ApplyResource submits a raw YAML/JSON manifest to the server.
// The kind field in the manifest is used to route to the correct endpoint.
func (c *Client) ApplyResource(ctx context.Context, raw []byte) (ApplyResult, error) {
	// Decode just the TypeMeta to determine which endpoint to call.
	var meta v1.TypeMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return ApplyResult{}, fmt.Errorf("decode kind: %w", err)
	}

	switch meta.Kind {
	case "Node":
		return c.applyNode(ctx, raw)
	case "Project":
		return c.applyProject(ctx, raw)
	case "Secret":
		return c.applySecret(ctx, raw)
	case "ProjectGroup":
		return c.applyProjectGroup(ctx, raw)
	default:
		return ApplyResult{}, fmt.Errorf("unsupported kind %q", meta.Kind)
	}
}

// applyNode creates or updates a Node manifest. It tries POST first; on 409
// Conflict it falls back to PUT to update the existing resource.
func (c *Client) applyNode(ctx context.Context, raw []byte) (ApplyResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/nodes",
		bytes.NewReader(raw))
	if err != nil {
		return ApplyResult{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	// On 409, fall back to PUT for update.
	if resp.StatusCode == http.StatusConflict {
		_ = resp.Body.Close()

		var meta struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &meta); err != nil {
			return ApplyResult{}, fmt.Errorf("decode name for update: %w", err)
		}

		putReq, err := http.NewRequestWithContext(ctx, http.MethodPut,
			c.BaseURL+"/api/v1/nodes/"+meta.Metadata.Name, bytes.NewReader(raw))
		if err != nil {
			return ApplyResult{}, fmt.Errorf("build PUT request: %w", err)
		}
		putReq.Header.Set("Content-Type", "application/json")

		putResp, err := c.HTTPClient.Do(putReq)
		if err != nil {
			return ApplyResult{}, fmt.Errorf("PUT request failed: %w", err)
		}
		defer putResp.Body.Close()

		if err := checkStatus(putResp); err != nil {
			return ApplyResult{}, err
		}

		var node v1.Node
		if err := json.NewDecoder(putResp.Body).Decode(&node); err != nil {
			return ApplyResult{}, fmt.Errorf("decode response: %w", err)
		}
		return ApplyResult{Resource: node, Created: false}, nil
	}

	if err := checkStatus(resp); err != nil {
		return ApplyResult{}, err
	}

	var node v1.Node
	if err := json.NewDecoder(resp.Body).Decode(&node); err != nil {
		return ApplyResult{}, fmt.Errorf("decode response: %w", err)
	}
	return ApplyResult{Resource: node, Created: true}, nil
}

// GetProjects fetches projects from the server. If phase is non-empty, only
// projects in that phase are returned (maps to the ?phase= query parameter).
func (c *Client) GetProjects(ctx context.Context, phase string) (v1.ProjectList, error) {
	url := c.BaseURL + "/api/v1/projects"
	if phase != "" {
		url += "?phase=" + phase
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return v1.ProjectList{}, fmt.Errorf("build request: %w", err)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return v1.ProjectList{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if err := checkStatus(resp); err != nil {
		return v1.ProjectList{}, err
	}

	var list v1.ProjectList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return v1.ProjectList{}, fmt.Errorf("decode response: %w", err)
	}
	return list, nil
}

// GetProject fetches a single project by name.
func (c *Client) GetProject(ctx context.Context, name string) (v1.Project, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/v1/projects/"+name, nil)
	if err != nil {
		return v1.Project{}, fmt.Errorf("build request: %w", err)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return v1.Project{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if err := checkStatus(resp); err != nil {
		return v1.Project{}, err
	}

	var project v1.Project
	if err := json.NewDecoder(resp.Body).Decode(&project); err != nil {
		return v1.Project{}, fmt.Errorf("decode response: %w", err)
	}
	return project, nil
}

// RestartProject asks the server to recreate every service of a project and
// returns the project as stored.
func (c *Client) RestartProject(ctx context.Context, name string) (v1.Project, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/projects/"+name+"/restart", nil)
	if err != nil {
		return v1.Project{}, fmt.Errorf("build request: %w", err)
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return v1.Project{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	if err := checkStatus(resp); err != nil {
		return v1.Project{}, err
	}
	var project v1.Project
	if err := json.NewDecoder(resp.Body).Decode(&project); err != nil {
		return v1.Project{}, fmt.Errorf("decode response: %w", err)
	}
	return project, nil
}

// DeleteProject removes a project by name.
// It returns (true, nil) when the project was deleted immediately (204 No Content)
// and (false, nil) when the project has been marked for graceful termination
// (202 Accepted). When force is true, the server bypasses the two-phase
// lifecycle and hard-deletes the project regardless of current phase.
func (c *Client) DeleteProject(ctx context.Context, name string, force bool) (deleted bool, err error) {
	url := c.BaseURL + "/api/v1/projects/" + name
	if force {
		url += "?force=true"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, url, nil)
	if err != nil {
		return false, fmt.Errorf("build request: %w", err)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if err := checkStatus(resp); err != nil {
		return false, err
	}
	return resp.StatusCode == http.StatusNoContent, nil
}

// applyProject creates or updates a Project manifest. It tries POST first; on 409
// Conflict it falls back to PUT to update the existing resource.
func (c *Client) applyProject(ctx context.Context, raw []byte) (ApplyResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/projects",
		bytes.NewReader(raw))
	if err != nil {
		return ApplyResult{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	// On 409, fall back to PUT for update.
	if resp.StatusCode == http.StatusConflict {
		postErr := checkStatus(resp)
		_ = resp.Body.Close()

		var meta struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &meta); err != nil {
			return ApplyResult{}, fmt.Errorf("decode name for update: %w", err)
		}

		putReq, err := http.NewRequestWithContext(ctx, http.MethodPut,
			c.BaseURL+"/api/v1/projects/"+meta.Metadata.Name, bytes.NewReader(raw))
		if err != nil {
			return ApplyResult{}, fmt.Errorf("build PUT request: %w", err)
		}
		putReq.Header.Set("Content-Type", "application/json")

		putResp, err := c.HTTPClient.Do(putReq)
		if err != nil {
			return ApplyResult{}, fmt.Errorf("PUT request failed: %w", err)
		}
		defer putResp.Body.Close()

		if err := checkStatus(putResp); err != nil {
			// A hostname conflict can reject creation even though this resource name
			// is free. Preserve that conflict instead of reporting the fallback's 404.
			if putResp.StatusCode == http.StatusNotFound {
				return ApplyResult{}, postErr
			}
			return ApplyResult{}, err
		}

		var project v1.Project
		if err := json.NewDecoder(putResp.Body).Decode(&project); err != nil {
			return ApplyResult{}, fmt.Errorf("decode response: %w", err)
		}
		return ApplyResult{Resource: project, Created: false}, nil
	}

	if err := checkStatus(resp); err != nil {
		return ApplyResult{}, err
	}

	var project v1.Project
	if err := json.NewDecoder(resp.Body).Decode(&project); err != nil {
		return ApplyResult{}, fmt.Errorf("decode response: %w", err)
	}
	return ApplyResult{Resource: project, Created: true}, nil
}

// GetSecrets fetches all secrets from the server.
//
// The returned objects carry real secret values (the API does not redact); it
// is the CLI presentation layer's responsibility never to print them.
func (c *Client) GetSecrets(ctx context.Context) (v1.SecretList, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/v1/secrets", nil)
	if err != nil {
		return v1.SecretList{}, fmt.Errorf("build request: %w", err)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return v1.SecretList{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if err := checkStatus(resp); err != nil {
		return v1.SecretList{}, err
	}

	var list v1.SecretList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return v1.SecretList{}, fmt.Errorf("decode response: %w", err)
	}
	return list, nil
}

// GetSecret fetches a single secret by name. The returned object carries real
// values — callers must redact before display.
func (c *Client) GetSecret(ctx context.Context, name string) (v1.Secret, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/v1/secrets/"+name, nil)
	if err != nil {
		return v1.Secret{}, fmt.Errorf("build request: %w", err)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return v1.Secret{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if err := checkStatus(resp); err != nil {
		return v1.Secret{}, err
	}

	var secret v1.Secret
	if err := json.NewDecoder(resp.Body).Decode(&secret); err != nil {
		return v1.Secret{}, fmt.Errorf("decode response: %w", err)
	}
	return secret, nil
}

// DeleteSecret removes a secret by name.
func (c *Client) DeleteSecret(ctx context.Context, name string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.BaseURL+"/api/v1/secrets/"+name, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	return checkStatus(resp)
}

// applySecret creates or updates a Secret manifest. It tries POST first; on 409
// Conflict it falls back to PUT to update the existing resource (rotation).
func (c *Client) applySecret(ctx context.Context, raw []byte) (ApplyResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/secrets",
		bytes.NewReader(raw))
	if err != nil {
		return ApplyResult{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	// On 409, fall back to PUT for update.
	if resp.StatusCode == http.StatusConflict {
		_ = resp.Body.Close()

		var meta struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &meta); err != nil {
			return ApplyResult{}, fmt.Errorf("decode name for update: %w", err)
		}

		putReq, err := http.NewRequestWithContext(ctx, http.MethodPut,
			c.BaseURL+"/api/v1/secrets/"+meta.Metadata.Name, bytes.NewReader(raw))
		if err != nil {
			return ApplyResult{}, fmt.Errorf("build PUT request: %w", err)
		}
		putReq.Header.Set("Content-Type", "application/json")

		putResp, err := c.HTTPClient.Do(putReq)
		if err != nil {
			return ApplyResult{}, fmt.Errorf("PUT request failed: %w", err)
		}
		defer putResp.Body.Close()

		if err := checkStatus(putResp); err != nil {
			return ApplyResult{}, err
		}

		var secret v1.Secret
		if err := json.NewDecoder(putResp.Body).Decode(&secret); err != nil {
			return ApplyResult{}, fmt.Errorf("decode response: %w", err)
		}
		return ApplyResult{Resource: secret, Created: false}, nil
	}

	if err := checkStatus(resp); err != nil {
		return ApplyResult{}, err
	}

	var secret v1.Secret
	if err := json.NewDecoder(resp.Body).Decode(&secret); err != nil {
		return ApplyResult{}, fmt.Errorf("decode response: %w", err)
	}
	return ApplyResult{Resource: secret, Created: true}, nil
}

// APIError represents a parsed RFC 9457 Problem Details response from the
// server. It implements the error interface so callers can use errors.As to
// inspect server errors programmatically.
type APIError struct {
	StatusCode int
	Status     string   // e.g. "409 Conflict"
	Title      string   // e.g. "Conflict"
	Detail     string   // e.g. "cannot delete node ...: 1 project(s) still assigned"
	Errors     []string // validation sub-errors, if any
}

// Error returns a clean, human-readable error message.
//
//   - With detail:           Conflict: cannot delete node "test-node": 1 project(s) still assigned
//   - With validation errors: Validation Error: name is required; endpoint must be a valid URL
//   - Fallback (unparseable): server returned 409 Conflict: <raw body>
func (e *APIError) Error() string {
	if e.Title != "" && e.Detail != "" {
		return fmt.Sprintf("%s: %s", e.Title, e.Detail)
	}
	if e.Title != "" && len(e.Errors) > 0 {
		return fmt.Sprintf("%s: %s", e.Title, strings.Join(e.Errors, "; "))
	}
	if e.Detail != "" {
		return e.Detail
	}
	if len(e.Errors) > 0 {
		return strings.Join(e.Errors, "; ")
	}
	// Title-only (no detail or errors).
	if e.Title != "" {
		return e.Title
	}
	return fmt.Sprintf("server returned %s", e.Status)
}

// problemJSON is the wire format for RFC 9457 Problem Details.
type problemJSON struct {
	Title  string   `json:"title"`
	Status int      `json:"status"`
	Detail string   `json:"detail"`
	Errors []string `json:"errors"`
}

// ParseAPIError attempts to parse an RFC 9457 Problem Details JSON body and
// returns an APIError. If the body is not valid Problem JSON, the raw body is
// stored in Detail as a fallback.
func ParseAPIError(body []byte, httpStatus string, statusCode int) *APIError {
	var p problemJSON
	if err := json.Unmarshal(body, &p); err == nil && p.Title != "" {
		return &APIError{
			StatusCode: statusCode,
			Status:     httpStatus,
			Title:      p.Title,
			Detail:     p.Detail,
			Errors:     p.Errors,
		}
	}

	// Fallback: unparseable body.
	raw := strings.TrimSpace(string(body))
	return &APIError{
		StatusCode: statusCode,
		Status:     httpStatus,
		Detail:     fmt.Sprintf("server returned %s: %s", httpStatus, raw),
	}
}

// checkStatus returns an error if the HTTP response indicates a failure.
func checkStatus(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	body, _ := io.ReadAll(resp.Body)
	return ParseAPIError(bytes.TrimSpace(body), resp.Status, resp.StatusCode)
}
