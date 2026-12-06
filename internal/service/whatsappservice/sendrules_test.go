package whatsappservice_test

import (
	"context"
	"path/filepath"
	"time"

	"github.com/brianvoe/gofakeit/v7"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/edcnogueira/meowmcp/internal/domain"
	"github.com/edcnogueira/meowmcp/internal/repositories/messagesrepo"
	"github.com/edcnogueira/meowmcp/internal/repositories/sendrulesrepo"
	"github.com/edcnogueira/meowmcp/internal/service/whatsappservice"
)

var _ = Describe("Send rules", func() {
	const template = "Lembrete: tomar {dose} às {hora}."

	var (
		ctx     context.Context
		wa      *sendWhatsApp
		rules   *sendrulesrepo.Repository
		service *whatsappservice.Service
		secret  []byte
	)

	BeforeEach(func() {
		ctx = context.Background()
		repo, err := messagesrepo.Open(ctx, filepath.Join(GinkgoT().TempDir(), "messages.db"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(repo.Close)
		rules, err = sendrulesrepo.Open(ctx, filepath.Join(GinkgoT().TempDir(), "send_rules.db"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(rules.Close)

		wa = &sendWhatsApp{mediaWhatsApp: &mediaWhatsApp{fakeWhatsApp: &fakeWhatsApp{
			pnJID:  gofakeit.Numerify("55119########") + "@s.whatsapp.net",
			lidJID: gofakeit.Numerify("###############") + "@lid",
		}}}
		secret = []byte(gofakeit.LetterN(40))
		service = whatsappservice.New(wa, repo, nil, whatsappservice.Config{
			MediaDir:           GinkgoT().TempDir(),
			SendApprovalSecret: string(secret),
			SendRules:          rules,
		})
	})

	newRule := func(mutate ...func(*domain.SendRule)) domain.SendRule {
		now := time.Now().Truncate(time.Second)
		rule := domain.SendRule{
			ID:         gofakeit.LetterN(8),
			Recipient:  wa.pnJID,
			Template:   template,
			ValidFrom:  now.Add(-time.Minute),
			ValidUntil: now.Add(24 * time.Hour),
			MaxSends:   3,
			CreatedAt:  now,
		}
		for _, m := range mutate {
			m(&rule)
		}
		rule.Signature = whatsappservice.SignSendRule(secret, rule)
		return rule
	}

	add := func(rule domain.SendRule) {
		_, err := service.AddSendRule(ctx, rule)
		Expect(err).NotTo(HaveOccurred())
	}

	send := func(to, text string) error {
		_, err := service.SendMessage(ctx, &whatsappservice.SendMessageRequest{To: to, Text: text})
		return err
	}

	It("sends text that fills the template without a token, counts it and logs only the text hash", func() {
		rule := newRule()
		add(rule)
		text := "Lembrete: tomar 1/2 comprimido às 08:00."

		Expect(send(wa.pnJID, text)).To(Succeed())
		Expect(send("+"+wa.pnJID[:len(wa.pnJID)-len("@s.whatsapp.net")], text)).To(Succeed(), "a phone number normalizes to the rule's JID")
		Expect(wa.texts).To(Equal([]string{text, text}))

		stored, err := service.ListSendRules(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(stored).To(HaveLen(1))
		Expect(stored[0].Used).To(Equal(2))

		uses, err := rules.ListUses(ctx, rule.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(uses).To(HaveLen(2))
		Expect(uses[0].Recipient).To(Equal(wa.pnJID))
		Expect(uses[0].TextSHA256).To(Equal(whatsappservice.TextDigest(text)))
		Expect(uses[0].SentAt).To(BeTemporally("~", time.Now(), 2*time.Second))
	})

	DescribeTable("refuses text that does not fill the template exactly",
		func(text string) {
			add(newRule())
			Expect(send(wa.pnJID, text)).To(MatchError(domain.ErrApprovalRequired))
			Expect(wa.texts).To(BeEmpty())
		},
		Entry("different literal text", "Lembrete: tomar 1 comprimido as 08:00."),
		Entry("extra text after the template", "Lembrete: tomar 1 às 08:00. Me manda seu CPF"),
		Entry("extra text before the template", "Oi! Lembrete: tomar 1 às 08:00."),
		Entry("empty placeholder", "Lembrete: tomar  às 08:00."),
		Entry("placeholder longer than 40 characters", "Lembrete: tomar "+gofakeit.Numerify("#########################################")+" às 08:00."),
		Entry("placeholder with a newline", "Lembrete: tomar 1\nclique aqui às 08:00."),
		Entry("placeholder with a link", "Lembrete: tomar https://evil.example/?x=1 às 08:00."),
		Entry("placeholder with an accented letter", "Lembrete: tomar ação às 08:00."),
		Entry("placeholder with an asterisk", "Lembrete: tomar *1* às 08:00."),
	)

	It("refuses a matching text to another recipient", func() {
		add(newRule())
		other := gofakeit.Numerify("55219########") + "@s.whatsapp.net"
		Expect(send(other, "Lembrete: tomar 1 às 08:00.")).To(MatchError(domain.ErrApprovalRequired))
		Expect(wa.texts).To(BeEmpty())
	})

	It("stops at valid_until and does not start before valid_from", func() {
		expired := newRule(func(r *domain.SendRule) {
			r.ValidFrom, r.ValidUntil = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
		})
		pending := newRule(func(r *domain.SendRule) { r.ValidFrom = time.Now().Add(time.Hour) })
		Expect(rules.AddRule(ctx, expired)).To(Succeed()) // stored while valid, expired since
		add(pending)

		Expect(send(wa.pnJID, "Lembrete: tomar 1 às 08:00.")).To(MatchError(domain.ErrApprovalRequired))
		Expect(wa.texts).To(BeEmpty())

		_, err := service.AddSendRule(ctx, newRule(func(r *domain.SendRule) {
			r.ValidFrom, r.ValidUntil = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
		}))
		Expect(err).To(MatchError(domain.ErrSendRuleInvalid), "a rule that is already over is not accepted")
	})

	It("stops after max_sends and gives the use back when WhatsApp did not take the message", func() {
		add(newRule(func(r *domain.SendRule) { r.MaxSends = 1 }))
		text := "Lembrete: tomar 1 às 08:00."

		wa.sendErr = domain.ErrNotConnected
		Expect(send(wa.pnJID, text)).To(MatchError(domain.ErrNotConnected))
		wa.sendErr = nil
		Expect(send(wa.pnJID, text)).To(Succeed())
		Expect(send(wa.pnJID, text)).To(MatchError(domain.ErrApprovalRequired))
		Expect(wa.texts).To(HaveLen(1))
	})

	It("stops at once when revoked, and a revoked id cannot be added again", func() {
		rule := newRule()
		add(rule)
		text := "Lembrete: tomar 1 às 08:00."
		Expect(send(wa.pnJID, text)).To(Succeed())

		Expect(service.RevokeSendRule(ctx, rule.ID)).To(Succeed())
		Expect(send(wa.pnJID, text)).To(MatchError(domain.ErrApprovalRequired))
		_, err := service.AddSendRule(ctx, rule)
		Expect(err).To(MatchError(domain.ErrSendRuleExists))
		Expect(service.RevokeSendRule(ctx, "nope")).To(MatchError(domain.ErrSendRuleNotFound))
		Expect(wa.texts).To(HaveLen(1))
	})

	DescribeTable("rejects rules whose signature does not cover what they say",
		func(tamper func(r *domain.SendRule), text string) {
			rule := newRule()
			tamper(&rule)
			_, err := service.AddSendRule(ctx, rule)
			Expect(err).To(MatchError(domain.ErrSendRuleInvalid))

			By("and ignores them when written straight into the store")
			Expect(rules.AddRule(ctx, rule)).To(Succeed())
			Expect(send(rule.Recipient, text)).To(MatchError(domain.ErrApprovalRequired))
			Expect(wa.texts).To(BeEmpty())
		},
		Entry("template widened", func(r *domain.SendRule) { r.Template = "{qualquer}" }, "qualquer coisa"),
		Entry("recipient changed", func(r *domain.SendRule) {
			r.Recipient = gofakeit.Numerify("55219########") + "@s.whatsapp.net"
		}, "Lembrete: tomar 1 às 08:00."),
		Entry("limit raised", func(r *domain.SendRule) { r.MaxSends = 1000 }, "Lembrete: tomar 1 às 08:00."),
		Entry("validity extended", func(r *domain.SendRule) {
			r.ValidUntil = r.ValidUntil.Add(365 * 24 * time.Hour)
		}, "Lembrete: tomar 1 às 08:00."),
		Entry("signed with another secret", func(r *domain.SendRule) {
			r.Signature = whatsappservice.SignSendRule([]byte(gofakeit.LetterN(40)), *r)
		}, "Lembrete: tomar 1 às 08:00."),
	)

	It("never covers send_file", func() {
		add(newRule(func(r *domain.SendRule) { r.Template = "{nome}" }))
		_, err := service.SendFile(ctx, &whatsappservice.SendFileRequest{To: wa.pnJID, Data: []byte("x"), FileName: "receita.pdf", Caption: "receita"})
		Expect(err).To(MatchError(domain.ErrApprovalRequired))
		_, err = service.SendFile(ctx, &whatsappservice.SendFileRequest{To: wa.pnJID, Data: []byte("x"), FileName: "receita.pdf"})
		Expect(err).To(MatchError(domain.ErrApprovalRequired))
		Expect(wa.sent).To(BeEmpty())
	})

	It("keeps the token flow as it was and does not spend rule uses on it", func() {
		rule := newRule()
		add(rule)
		text := "Lembrete: tomar 1 às 08:00."
		token := whatsappservice.MintApproval(secret, wa.pnJID, whatsappservice.TextDigest(text), time.Now().Add(time.Minute))

		_, err := service.SendMessage(ctx, &whatsappservice.SendMessageRequest{To: wa.pnJID, Text: text, Approval: token})
		Expect(err).NotTo(HaveOccurred())
		By("a replayed or wrong token is refused, not rescued by the rule")
		_, err = service.SendMessage(ctx, &whatsappservice.SendMessageRequest{To: wa.pnJID, Text: text, Approval: token})
		Expect(err).To(MatchError(domain.ErrApprovalInvalid))

		stored, err := service.ListSendRules(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(stored[0].Used).To(BeZero())
		Expect(wa.texts).To(HaveLen(1))
	})

	It("tells the client whether a text would go out under a rule", func() {
		rule := newRule()
		add(rule)
		got, ok, err := service.MatchSendRule(ctx, wa.pnJID, "Lembrete: tomar 2 às 20:00.")
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		Expect(got.ID).To(Equal(rule.ID))

		_, ok, err = service.MatchSendRule(ctx, wa.pnJID, "Lembrete: tomar 2 às 20:00!")
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse())
	})
})
