package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

type gqlErr struct {
	Message    string `json:"message"`
	Path       []any  `json:"path"`
	Extensions struct {
		Code   string `json:"code"`
		Reason string `json:"reason"`
	} `json:"extensions"`
}

// scryerError is a GraphQL-level error. The data that did resolve is still decoded,
// so callers can tolerate failures on aliases they have a fallback for.
type scryerError struct{ errs []gqlErr }

func (e *scryerError) Error() string {
	msgs := make([]string, len(e.errs))
	for i, x := range e.errs {
		msgs[i] = x.Message
	}
	return strings.Join(msgs, "; ")
}

func (e *scryerError) status() int {
	code := http.StatusBadGateway
	for _, x := range e.errs {
		switch x.Extensions.Code {
		case "AUTHENTICATION_REQUIRED":
			return http.StatusUnauthorized
		case "UNAUTHORIZED":
			code = http.StatusForbidden
		case "NOT_FOUND":
			if code == http.StatusBadGateway {
				code = http.StatusNotFound
			}
		}
	}
	return code
}

// onlyOn reports whether every error is on one of the given top-level aliases.
func (e *scryerError) onlyOn(aliases ...string) bool {
	if len(e.errs) == 0 {
		return false
	}
	for _, x := range e.errs {
		if len(x.Path) == 0 || !slices.Contains(aliases, fmt.Sprint(x.Path[0])) {
			return false
		}
	}
	return true
}

// gql runs one GraphQL document against Scryer with the caller's API key.
func (b *bridge) gql(ctx context.Context, token, query string, vars map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.scryerURL+"/graphql", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var r struct {
		Data   json.RawMessage `json:"data"`
		Errors []gqlErr        `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return fmt.Errorf("scryer: HTTP %d: %w", resp.StatusCode, err)
	}
	if len(r.Data) > 0 && string(r.Data) != "null" && out != nil {
		if err := json.Unmarshal(r.Data, out); err != nil {
			return err
		}
	}
	if len(r.Errors) > 0 {
		return &scryerError{r.Errors}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			return &httpError{http.StatusUnauthorized, "scryer: HTTP 401"}
		case http.StatusForbidden:
			return &httpError{http.StatusForbidden, "scryer: HTTP 403"}
		}
		return fmt.Errorf("scryer: HTTP %d", resp.StatusCode)
	}
	return nil
}
