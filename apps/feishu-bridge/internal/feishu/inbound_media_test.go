package feishu

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
)

// groupKindFixture builds a group receive event of the given message kind.
func groupKindFixture(kind, contentJSON string) string {
	return `{` + fixtureHeader + `,
  "event": {
    "sender": {
      "sender_id": {"open_id": "ou_human", "user_id": "u1", "union_id": "un1"},
      "sender_type": "user",
      "tenant_key": "tk"
    },
    "message": {
      "message_id": "om_media1",
      "root_id": "om_root9",
      "parent_id": "om_parent9",
      "create_time": "1700000000000",
      "chat_id": "oc_group1",
      "chat_type": "group",
      "message_type": "` + kind + `",
      "content": ` + strconvQuote(contentJSON) + `,
      "mentions": []
    }
  }
}`
}

// opusOggBytes is a minimal ogg container with an OpusHead identification
// header — the shape Feishu voice messages are delivered in.
func opusOggBytes() []byte {
	b := []byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00")
	b = append(b, []byte("\x01\x00\x00\x00OpusHead")...)
	return append(b, make([]byte, 19)...)
}

// mp4Bytes is a minimal ftyp-boxed MP4 lead-in with a brand Go sniffs as
// video/mp4.
func mp4Bytes() []byte {
	return append([]byte("\x00\x00\x00\x18ftypmp42\x00\x00\x02\x00isomiso2"), make([]byte, 32)...)
}

func TestParseEventKeepsVoiceAndScreenRecordingResources(t *testing.T) {
	c := New(Options{AppID: "cli_a", AppSecret: "s", OpenID: "ou_bot"})

	raw := groupKindFixture("audio", `{"duration":2000,"file_key":"vc_voice1"}`)
	m := c.parseEvent(decodeEvent(t, raw))
	if m == nil {
		t.Fatal("voice message was dropped")
	}
	if m.Unsupported {
		t.Fatal("voice message was marked unsupported")
	}
	if len(m.Resources) != 1 || m.Resources[0].Key != "vc_voice1" || m.Resources[0].Kind != "audio" || m.Resources[0].Name != "" {
		t.Fatalf("voice resources = %+v", m.Resources)
	}

	raw = groupKindFixture("media", `{"file_key":"vc_media1","image_key":"vc_poster","file_name":"录屏演示.mp4","duration":6000}`)
	m = c.parseEvent(decodeEvent(t, raw))
	if m == nil {
		t.Fatal("screen-recording message was dropped")
	}
	if m.Unsupported {
		t.Fatal("screen-recording message was marked unsupported")
	}
	if len(m.Resources) != 1 || m.Resources[0].Key != "vc_media1" || m.Resources[0].Kind != "media" || m.Resources[0].Name != "录屏演示.mp4" {
		t.Fatalf("media resources = %+v (poster must not become a resource)", m.Resources)
	}

	// Original quote, order and sender evidence survive: root, parent and
	// sender open id travel unchanged with the media message.
	if m.RootID != "om_root9" || m.ParentID != "om_parent9" || m.SenderOpenID != "ou_human" {
		t.Fatalf("message identity = %+v", m)
	}

	// Genuinely unknown kinds stay unsupported.
	raw = groupKindFixture("share_chat", `{"chat_id":"oc_other"}`)
	m = c.parseEvent(decodeEvent(t, raw))
	if m == nil || !m.Unsupported {
		t.Fatalf("unknown kind unsupported = %+v", m)
	}
	if len(m.Resources) != 0 {
		t.Fatalf("unknown kind leaked resources = %+v", m.Resources)
	}
}

func TestDownloadVoiceAndScreenRecordingNamesAndTypes(t *testing.T) {
	ogg := opusOggBytes()
	mock, base := newDownloadMock(t, ogg, http.StatusOK, "file")
	_ = mock
	c := newTestClient(base, nil)
	dir := t.TempDir()

	att, err := c.Download(context.Background(), "om_msg1", Resource{Key: "vc_voice1", Kind: "audio"}, dir, 1<<20)
	if err != nil {
		t.Fatalf("voice Download: %v", err)
	}
	if att.ContentType != "audio/ogg" {
		t.Fatalf("voice ContentType = %q", att.ContentType)
	}
	if base := strings.TrimSuffix(att.Name, ".opus"); base == att.Name || !strings.HasPrefix(base, idempotencyUUID("vc_voice1")[:12]) || !strings.Contains(base, "voice-note") {
		t.Fatalf("voice name = %q, want digest-prefixed voice-note.opus", att.Name)
	}
	got, err := os.ReadFile(att.Path)
	if err != nil || string(got) != string(ogg) {
		t.Fatalf("voice content mismatch: %v", err)
	}

	mp4 := mp4Bytes()
	mock2, base2 := newDownloadMock(t, mp4, http.StatusOK, "file")
	_ = mock2
	c2 := newTestClient(base2, nil)

	// A display name is preserved; the sniffed type travels alongside.
	named, err := c2.Download(context.Background(), "om_msg1", Resource{Key: "vc_media1", Kind: "media", Name: "录屏演示.mp4"}, dir, 1<<20)
	if err != nil {
		t.Fatalf("named media Download: %v", err)
	}
	if named.ContentType != "video/mp4" || !strings.HasSuffix(named.Name, "录屏演示.mp4") {
		t.Fatalf("named media = %+v", named)
	}

	// A nameless screen recording gets a suitable default name and type.
	plain, err := c2.Download(context.Background(), "om_msg1", Resource{Key: "vc_media2", Kind: "media"}, dir, 1<<20)
	if err != nil {
		t.Fatalf("nameless media Download: %v", err)
	}
	if plain.ContentType != "video/mp4" || !strings.HasSuffix(plain.Name, "screen-recording.mp4") {
		t.Fatalf("nameless media = %+v", plain)
	}
}
