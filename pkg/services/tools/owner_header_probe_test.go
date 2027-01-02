package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/cupogo/andvari/models/oid"
	mcp "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/liut/morign/pkg/models/mcps"
	"github.com/liut/morign/pkg/services/stores"
	auth "github.com/liut/simpauth"
)

// 复现探针：ownerSession 头部能否经由 AddServer→Invoke→mcp-go 传输抵达 MCP 服务。
// 用 worker 侧同款身份 ctx（注入用户 + 会话锚点）。
func TestOwnerSessionHeaderReachesMCPServer(t *testing.T) {
	var mu sync.Mutex
	var last http.Header

	mcpSrv := mcpserver.NewMCPServer("strata", "1.0.0")
	mcpSrv.AddTools(mcpserver.ServerTool{
		Tool: mcp.NewTool("exec"),
		Handler: func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("done"), nil
		},
	})
	inner := mcpserver.NewStreamableHTTPServer(mcpSrv)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		last = r.Header.Clone()
		mu.Unlock()
		inner.ServeHTTP(w, r)
	}))
	defer ts.Close()

	reg := NewRegistry(nil)
	sb := streamableServerBasic("strata", ts.URL)
	sb.HeaderFunc = stores.HeaderFuncFor(mcps.HeaderCateOwnerID | mcps.HeaderCateSessionID)
	if err := reg.AddServer(context.Background(), sb); err != nil {
		t.Fatalf("AddServer: %v", err)
	}

	owner := oid.NewID(oid.OtAccount)
	csid := oid.NewID(oid.OtEvent).String()
	ctx := auth.ContextWithUser(context.Background(), &auth.User{OID: owner.String(), UID: "u1"})
	ctx = stores.ContextWithConvoID(ctx, csid)

	res, err := reg.Invoke(ctx, "strata__exec", nil)
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if mcps.IsToolError(res) {
		t.Fatalf("tool error: %v", res)
	}

	mu.Lock()
	h := last
	mu.Unlock()
	if h == nil {
		t.Fatal("no request captured")
	}
	if got := h.Get("X-Owner-Id"); got != owner.String() {
		t.Errorf("X-Owner-Id = %q, want %q", got, owner.String())
	}
	if got := h.Get("X-Session-Id"); got != csid {
		t.Errorf("X-Session-Id = %q, want %q", got, csid)
	}
}
