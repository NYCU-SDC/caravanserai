package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	v1 "NYCU-SDC/caravanserai/api/v1"
)

func (c *Client) GetProjectGroups(ctx context.Context) (v1.ProjectGroupList, error) {
	var list v1.ProjectGroupList
	err := c.projectGroupRequest(ctx, http.MethodGet, "", nil, &list)
	return list, err
}

func (c *Client) GetProjectGroup(ctx context.Context, name string) (v1.ProjectGroup, error) {
	var group v1.ProjectGroup
	err := c.projectGroupRequest(ctx, http.MethodGet, "/"+name, nil, &group)
	return group, err
}

func (c *Client) DeleteProjectGroup(ctx context.Context, name string) error {
	return c.projectGroupRequest(ctx, http.MethodDelete, "/"+name, nil, nil)
}

func (c *Client) applyProjectGroup(ctx context.Context, raw []byte) (ApplyResult, error) {
	var group v1.ProjectGroup
	err := c.projectGroupRequest(ctx, http.MethodPost, "", raw, &group)
	created := true
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict {
		var manifest v1.ProjectGroup
		if err := json.Unmarshal(raw, &manifest); err != nil {
			return ApplyResult{}, fmt.Errorf("decode projectgroup: %w", err)
		}
		err = c.projectGroupRequest(ctx, http.MethodPut, "/"+manifest.Name, raw, &group)
		created = false
	}
	if err != nil {
		return ApplyResult{}, err
	}
	return ApplyResult{Resource: group, Created: created}, nil
}

func (c *Client) projectGroupRequest(ctx context.Context, method, path string, raw []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+"/api/v1/projectgroups"+path, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	if raw != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkStatus(resp); err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}
