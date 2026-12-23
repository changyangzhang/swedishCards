package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"swedishCards/internal/config"
	"swedishCards/internal/store"
)

func mcpTestServer(t *testing.T, token string) *httptest.Server {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := config.Config{BasicUser: "u", BasicPass: "p", MCPToken: token}
	srv := httptest.NewServer(NewServer(cfg, st, nil, nil).Router())
	t.Cleanup(srv.Close)
	return srv
}

func TestMCPAuth(t *testing.T) {
	for _, tc := range []struct {
		name, token, header string
		want                int
	}{
		{"disabled without a configured token", "", "Bearer ", http.StatusNotFound},
		{"no header", "secret", "", http.StatusUnauthorized},
		{"empty token", "secret", "Bearer ", http.StatusUnauthorized},
		{"wrong token", "secret", "Bearer nope", http.StatusUnauthorized},
		{"basic credentials", "secret", "Basic dTpw", http.StatusUnauthorized},
	} {
		srv := mcpTestServer(t, tc.token)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", nil)
		if tc.header != "" {
			req.Header.Set("Authorization", tc.header)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, res.StatusCode, tc.want)
		}
	}
}

func TestMCPTokenDoesNotOpenTheWebUI(t *testing.T) {
	srv := mcpTestServer(t, "secret")
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/cards", nil)
	req.Header.Set("Authorization", "Bearer secret")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("status %d, want 401", res.StatusCode)
	}
}

type bearerTransport string

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func TestMCPOverHTTP(t *testing.T) {
	ctx := context.Background()
	srv := mcpTestServer(t, "secret")
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport("secret")}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "create_card", Arguments: map[string]any{
		"swedish": "hus", "english": "house", "kind": "word",
	}})
	if err != nil || res.IsError {
		t.Fatalf("create over HTTP: %+v, %v", res, err)
	}
}
