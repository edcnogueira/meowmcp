package mcptransport_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"time"

	"github.com/brianvoe/gofakeit/v7"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/edcnogueira/meowmcp/internal/domain"
	"github.com/edcnogueira/meowmcp/internal/repositories/messagesrepo"
	"github.com/edcnogueira/meowmcp/internal/repositories/sendrulesrepo"
	"github.com/edcnogueira/meowmcp/internal/service/whatsappservice"
	"github.com/edcnogueira/meowmcp/internal/transport/mcptransport"
)

var _ = Describe("Send rules API", func() {
	var (
		ctx       context.Context
		transport *mcptransport.Transport
		server    *httptest.Server
		token     string
		secret    []byte
		recipient string
	)

	BeforeEach(func() {
		ctx = context.Background()
		repo, err := messagesrepo.Open(ctx, filepath.Join(GinkgoT().TempDir(), "messages.db"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(repo.Close)
		rules, err := sendrulesrepo.Open(ctx, filepath.Join(GinkgoT().TempDir(), "send_rules.db"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(rules.Close)

		recipient = gofakeit.Numerify("55119########") + "@s.whatsapp.net"
		secret = []byte(gofakeit.LetterN(40))
		service := whatsappservice.New(&fakeWhatsApp{pnJID: recipient}, repo, nil, whatsappservice.Config{
			MediaDir: GinkgoT().TempDir(), SendApprovalSecret: string(secret), SendRules: rules,
		})
		transport = mcptransport.New(service, mcptransport.Options{})
		DeferCleanup(transport.Close)
		token = gofakeit.LetterN(32)
		handler, err := transport.HTTPHandler(token)
		Expect(err).NotTo(HaveOccurred())
		server = httptest.NewServer(handler)
		DeferCleanup(server.Close)
	})

	call := func(method, path, body string, auth bool) (int, map[string]any) {
		req, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		if auth {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	signed := func(rule domain.SendRule) string {
		rule.Signature = whatsappservice.SignSendRule(secret, rule)
		body, err := json.Marshal(map[string]any{
			"id": rule.ID, "to": rule.Recipient, "template": rule.Template, "valid_from": rule.ValidFrom.Unix(),
			"valid_until": rule.ValidUntil.Unix(), "max_sends": rule.MaxSends, "created_at": rule.CreatedAt.Unix(),
			"signature": rule.Signature,
		})
		Expect(err).NotTo(HaveOccurred())
		return string(body)
	}

	It("adds a signed rule, matches, lists and revokes it, behind the bearer token", func() {
		now := time.Now()
		rule := domain.SendRule{ID: "dose", Recipient: recipient, Template: "Tomar {dose}", ValidFrom: now,
			ValidUntil: now.Add(time.Hour), MaxSends: 2, CreatedAt: now}

		status, _ := call(http.MethodPost, "/send-rules", signed(rule), false)
		Expect(status).To(Equal(http.StatusUnauthorized))

		forged := strings.Replace(signed(rule), `"max_sends":2`, `"max_sends":200`, 1)
		status, out := call(http.MethodPost, "/send-rules", forged, true)
		Expect(status).To(Equal(http.StatusBadRequest))
		Expect(out["error"]).To(ContainSubstring("bad signature"))

		status, out = call(http.MethodPost, "/send-rules", signed(rule), true)
		Expect(status).To(Equal(http.StatusCreated))
		Expect(out["status"]).To(Equal("active"))
		Expect(out).NotTo(HaveKey("signature"))

		status, out = call(http.MethodPost, "/send-rules/match", `{"to":"`+recipient+`","text":"Tomar 1"}`, true)
		Expect(status).To(Equal(http.StatusOK))
		Expect(out).To(Equal(map[string]any{"matched": true, "rule_id": "dose"}))

		status, _ = call(http.MethodDelete, "/send-rules/dose", "", true)
		Expect(status).To(Equal(http.StatusOK))
		status, out = call(http.MethodGet, "/send-rules", "", true)
		Expect(status).To(Equal(http.StatusOK))
		Expect(out["rules"]).To(HaveLen(1))
		Expect(out["rules"].([]any)[0].(map[string]any)["status"]).To(Equal("revoked"))

		status, out = call(http.MethodPost, "/send-rules/match", `{"to":"`+recipient+`","text":"Tomar 1"}`, true)
		Expect(status).To(Equal(http.StatusOK))
		Expect(out["matched"]).To(BeFalse())
		status, _ = call(http.MethodDelete, "/send-rules/unknown", "", true)
		Expect(status).To(Equal(http.StatusNotFound))
	})

	It("offers the agent no MCP tool that touches send rules", func() {
		mcpServer, err := transport.Server()
		Expect(err).NotTo(HaveOccurred())
		serverSide, clientSide := mcp.NewInMemoryTransports()
		serverSession, err := mcpServer.Connect(ctx, serverSide, nil)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(serverSession.Close)
		session, err := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "1"}, nil).Connect(ctx, clientSide, nil)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(session.Close)

		tools, err := session.ListTools(ctx, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(tools.Tools).NotTo(BeEmpty())
		for _, tool := range tools.Tools {
			Expect(strings.ToLower(tool.Name)).NotTo(ContainSubstring("rule"))
			props, _ := tool.InputSchema.(map[string]any)["properties"].(map[string]any)
			for name := range props {
				Expect(name).NotTo(ContainSubstring("rule"), tool.Name)
			}
		}
	})
})
