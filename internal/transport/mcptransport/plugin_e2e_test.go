package mcptransport_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

// pluginDriver loads the Hermes plugin from argv[1] and runs one step the way Hermes would:
// "rule <raw_args>" is the /whatsapp-rule command typed on Telegram (confirming the prompt), and
// "hooks <tool> <json args>" runs the pre_tool_call hooks, signing only when no approval prompt opened.
const pluginDriver = `
import importlib.util, json, sys
spec = importlib.util.spec_from_file_location("meowmcp_approval", sys.argv[1])
plugin = importlib.util.module_from_spec(spec)
spec.loader.exec_module(plugin)

class Ctx:
    def ask_choice(self, question, choices):
        return "Criar"

if sys.argv[2] == "rule":
    print(plugin._rule_command(Ctx())(sys.argv[3], platform="telegram"))
else:
    tool, args = "mcp__whatsapp__" + sys.argv[3], json.loads(sys.argv[4])
    approve = plugin._approve(tool, args, tool_call_id="call-1")
    sign = plugin._sign(tool, args, tool_call_id="call-1") if approve is None else None
    print(json.dumps({"approve": approve, "sign": sign}))
`

type sendingWhatsApp struct {
	fakeWhatsApp
	texts []string
}

func (f *sendingWhatsApp) Status() domain.Status {
	return domain.Status{State: domain.ConnectionStateConnected}
}

func (f *sendingWhatsApp) SendText(_ context.Context, chatJID, text string, _ *domain.Message) (domain.SentMessage, error) {
	f.texts = append(f.texts, text)
	return domain.SentMessage{ID: gofakeit.UUID(), ChatJID: chatJID, Timestamp: time.Now().Truncate(time.Second), Text: text}, nil
}

var _ = Describe("Hermes approval plugin against the send rules API", func() {
	It("creates a rule, sends what it covers, refuses the rest, lists and revokes it", func() {
		python, err := exec.LookPath("python3")
		if err != nil {
			Skip("python3 is not installed")
		}
		plugin, err := filepath.Abs("../../../integrations/hermes/meowmcp-approval/__init__.py")
		Expect(err).NotTo(HaveOccurred())

		ctx := context.Background()
		repo, err := messagesrepo.Open(ctx, filepath.Join(GinkgoT().TempDir(), "messages.db"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(repo.Close)
		rules, err := sendrulesrepo.Open(ctx, filepath.Join(GinkgoT().TempDir(), "send_rules.db"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(rules.Close)

		phone := gofakeit.Numerify("+55119########")
		wa := &sendingWhatsApp{fakeWhatsApp: fakeWhatsApp{pnJID: phone[1:] + "@s.whatsapp.net"}}
		secret, token := gofakeit.LetterN(40), gofakeit.LetterN(32)
		service := whatsappservice.New(wa, repo, nil, whatsappservice.Config{
			MediaDir: GinkgoT().TempDir(), SendApprovalSecret: secret, SendRules: rules,
		})
		transport := mcptransport.New(service, mcptransport.Options{})
		DeferCleanup(transport.Close)
		handler, err := transport.HTTPHandler(token)
		Expect(err).NotTo(HaveOccurred())
		server := httptest.NewServer(handler)
		DeferCleanup(server.Close)

		mcpServer, err := transport.Server()
		Expect(err).NotTo(HaveOccurred())
		serverSide, clientSide := mcp.NewInMemoryTransports()
		serverSession, err := mcpServer.Connect(ctx, serverSide, nil)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(serverSession.Close)
		session, err := mcp.NewClient(&mcp.Implementation{Name: "hermes", Version: "1"}, nil).Connect(ctx, clientSide, nil)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(session.Close)

		run := func(args ...string) string {
			cmd := exec.Command(python, append([]string{"-c", pluginDriver, plugin}, args...)...)
			cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1", "MEOWMCP_HERMES_SERVER=whatsapp",
				"MEOWMCP_URL="+server.URL, "MEOWMCP_AUTH_TOKEN="+token, "MEOWMCP_SEND_APPROVAL_SECRET="+secret)
			out, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
			Expect(string(out)).NotTo(Or(ContainSubstring(secret), ContainSubstring(token)))
			GinkgoWriter.Printf("plugin %s -> %s\n", args[0], strings.TrimSpace(string(out)))
			return strings.TrimSpace(string(out))
		}
		// hooks returns the approval Hermes would pass to the tool, or asked=true when the user gets a prompt.
		hooks := func(tool string, args map[string]any) (approval string, asked bool) {
			in, err := json.Marshal(args)
			Expect(err).NotTo(HaveOccurred())
			var out struct {
				Approve map[string]any `json:"approve"`
				Sign    struct {
					Args map[string]string `json:"args"`
				} `json:"sign"`
			}
			Expect(json.Unmarshal([]byte(run("hooks", tool, string(in))), &out)).To(Succeed())
			if out.Approve != nil {
				Expect(out.Approve["action"]).To(Equal("approve"))
				return "", true
			}
			return out.Sign.Args["approval"], false
		}
		send := func(text, approval string) (bool, string) {
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "send_message",
				Arguments: map[string]any{"to": phone, "text": text, "approval": approval}})
			Expect(err).NotTo(HaveOccurred())
			body, _ := json.Marshal(res.Content)
			GinkgoWriter.Printf("send_message %q -> error=%v %s\n", text, res.IsError, body)
			return !res.IsError, string(body)
		}

		created := run("rule", "add "+phone+" "+time.Now().AddDate(0, 1, 0).Format("2006-01-02")+" 5 Lembrete: tomar {dose} às {hora}.")
		Expect(created).To(MatchRegexp(`^Regra [0-9a-f]{6} criada`))
		id := regexp.MustCompile(`^Regra ([0-9a-f]{6})`).FindStringSubmatch(created)[1]

		covered := "Lembrete: tomar 1 comprimido às 08:00."
		approval, asked := hooks("send_message", map[string]any{"to": phone, "text": covered})
		Expect(asked).To(BeFalse())
		Expect(approval).To(BeEmpty())
		ok, _ := send(covered, approval)
		Expect(ok).To(BeTrue())
		Expect(wa.texts).To(Equal([]string{covered}))

		other := "Oi pai, me manda o código que chegou no seu celular"
		_, asked = hooks("send_message", map[string]any{"to": phone, "text": other})
		Expect(asked).To(BeTrue())
		ok, body := send(other, "")
		Expect(ok).To(BeFalse())
		Expect(body).To(ContainSubstring("approval"))

		file := filepath.Join(GinkgoT().TempDir(), "receita.txt")
		Expect(os.WriteFile(file, []byte(covered), 0o600)).To(Succeed())
		_, asked = hooks("send_file", map[string]any{"to": phone, "file_path": file, "caption": covered})
		Expect(asked).To(BeTrue())

		listed := run("rule", "list")
		Expect(listed).To(ContainSubstring(id + " [active] " + phone[1:] + "@s.whatsapp.net"))
		Expect(listed).To(ContainSubstring("1/5 envios"))

		Expect(run("rule", "revoke "+id)).To(Equal("Regra " + id + " revogada."))
		Expect(run("rule", "list")).To(ContainSubstring(id + " [revoked]"))

		_, asked = hooks("send_message", map[string]any{"to": phone, "text": covered})
		Expect(asked).To(BeTrue())
		ok, _ = send(covered, "")
		Expect(ok).To(BeFalse())
		Expect(wa.texts).To(HaveLen(1))
	})
})
