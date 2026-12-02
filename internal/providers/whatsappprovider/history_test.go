package whatsappprovider_test

import (
	"time"

	"github.com/brianvoe/gofakeit/v7"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"google.golang.org/protobuf/proto"

	"github.com/edcnogueira/meowmcp/internal/domain"
	"github.com/edcnogueira/meowmcp/internal/providers/whatsappprovider"
)

var _ = Describe("PhoneEntry", func() {
	viewOnceVideo := &waE2E.Message{VideoMessage: &waE2E.VideoMessage{ViewOnce: proto.Bool(true)}}

	DescribeTable("tells what a line of the phone's history is on screen",
		func(stub waWeb.WebMessageInfo_StubType, content *waE2E.Message, want domain.EntryKind) {
			entry := whatsappprovider.PhoneEntry(&waWeb.WebMessageInfo{MessageStubType: stub.Enum(), Message: content})

			Expect(entry.Kind).To(Equal(want))
		},
		Entry("a text message", waWeb.WebMessageInfo_UNKNOWN, &waE2E.Message{Conversation: proto.String(gofakeit.Sentence(3))}, domain.EntryMessage),
		Entry("content the server does not read is still a message", waWeb.WebMessageInfo_UNKNOWN,
			&waE2E.Message{AlbumMessage: &waE2E.AlbumMessage{ExpectedImageCount: proto.Uint32(2)}}, domain.EntryMessage),
		Entry("the block notice", waWeb.WebMessageInfo_BLOCK_CONTACT, nil, domain.EntryNotice),
		Entry("a deleted message as an iPhone lists it: empty, no stub", waWeb.WebMessageInfo_UNKNOWN, nil, domain.EntryDeleted),
		Entry("a deleted message with the revoke stub", waWeb.WebMessageInfo_REVOKE, nil, domain.EntryDeleted),
		Entry("a view-once video", waWeb.WebMessageInfo_UNKNOWN, viewOnceVideo, domain.EntryViewOnce),
		Entry("a wrapped view-once photo", waWeb.WebMessageInfo_UNKNOWN,
			&waE2E.Message{ViewOnceMessageV2: &waE2E.FutureProofMessage{Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{}}}}, domain.EntryViewOnce),
		Entry("an opened view-once", waWeb.WebMessageInfo_VIEWED_ONCE, nil, domain.EntryViewOnce),
	)

	It("keeps the key the phone addresses the line by", func() {
		id, member := gofakeit.UUID(), gofakeit.Numerify("###############")+"@lid"
		ts := time.Now().Truncate(time.Second)

		entry := whatsappprovider.PhoneEntry(&waWeb.WebMessageInfo{
			Key:              &waCommon.MessageKey{ID: proto.String(id), FromMe: proto.Bool(false), Participant: proto.String(member)},
			MessageTimestamp: proto.Uint64(uint64(ts.Unix())),
			Message:          &waE2E.Message{Conversation: proto.String(gofakeit.Sentence(3))},
		})

		Expect(entry.Message).To(Equal(domain.Message{ID: id, SenderJID: member, Timestamp: ts}))
	})
})
