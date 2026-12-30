package rss

import (
	"encoding/xml"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/wrapperspb"

	balecommon "github.com/TinyLittleWheatley/balerss/gen/bale/common"
	"github.com/TinyLittleWheatley/balerss/internal/bale"
)

func TestBuildRSS(t *testing.T) {
	chat := &bale.ChatHistory{
		Peer: bale.PeerInfo{
			ID:    1423188532,
			Type:  bale.PeerTypePrivate,
			Title: "احمدرضا آهنگریان",
			Nick:  "ara7698",
			About: "Sample chat description",
		},
		Users: map[int32]bale.UserSummary{
			1423188532: {ID: 1423188532, Name: "احمدرضا آهنگریان", Nick: "ara7698"},
			1733106472: {ID: 1733106472, Name: "Sajjad"},
		},
		Messages: []*balecommon.Pin{
			{
				SenderUid: 1423188532,
				Rid:       1001,
				Date:      1772967398242,
				Message: &balecommon.OriginalMessage{
					TextMessage: &balecommon.TextMessage{
						Text: "سلام سجاد\nچطوری؟ <test> & ]]> \x00ctrl",
					},
				},
				Reactions: []*balecommon.Reaction{
					{Code: "👍", Cardinality: &balecommon.Date{Value: 2}},
				},
			},
			{
				SenderUid: 1733106472,
				Rid:       1002,
				Date:      1772967498242,
				Message: &balecommon.OriginalMessage{
					DocumentMessage: &balecommon.DocumentMessage{
						FileId:             555,
						AccessHash:         999,
						FileSize:           12345,
						Name:               "photo.jpg",
						MimeType:           "image/jpeg",
						FileStorageVersion: wrapperspb.Int32(2),
						Ext: &balecommon.Ext{
							DocumentExPhoto: &balecommon.DocumentExPhoto{W: 800, H: 600},
						},
						Caption: &balecommon.TextMessage{Text: "Nice photo"},
					},
				},
				QuotedMessage: &balecommon.QuotedMessage{
					SenderUserId: 1423188532,
					QuotedMessageContent: &balecommon.OriginalMessage{
						TextMessage: &balecommon.TextMessage{Text: "Original quoted text"},
					},
				},
			},
			{
				SenderUid: 1733106472,
				Rid:       1003,
				Date:      1772967598242,
				Message: &balecommon.OriginalMessage{
					DeletedMessage: &balecommon.DeletedMessage{},
				},
			},
		},
	}

	raw, err := Build(chat, Options{
		SelfURL: "http://localhost:8080/?uid=1423188532",
		BaseURL: "http://localhost:8080",
		Now:     func() time.Time { return time.Unix(1700000000, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	var parsed struct {
		XMLName xml.Name `xml:"rss"`
		Version string   `xml:"version,attr"`
		Channel struct {
			Title string `xml:"title"`
			Links []struct {
				XMLName xml.Name
				Value   string `xml:",chardata"`
				Href    string `xml:"href,attr"`
			} `xml:"link"`
			Description string `xml:"description"`
			Items       []struct {
				Title       string `xml:"title"`
				Description string `xml:"description"`
				Creator     string `xml:"http://purl.org/dc/elements/1.1/ creator"`
				PubDate     string `xml:"pubDate"`
				GUID        string `xml:"guid"`
				Enclosure   *struct {
					URL    string `xml:"url,attr"`
					Length int64  `xml:"length,attr"`
					Type   string `xml:"type,attr"`
				} `xml:"enclosure"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("invalid RSS XML: %v\n%s", err, string(raw))
	}

	if parsed.Version != "2.0" {
		t.Errorf("version = %q, want 2.0", parsed.Version)
	}
	if parsed.Channel.Title != "احمدرضا آهنگریان" {
		t.Errorf("channel title = %q", parsed.Channel.Title)
	}
	var channelLink, selfLink string
	for _, l := range parsed.Channel.Links {
		if l.XMLName.Space == "" {
			channelLink = l.Value
		} else if l.XMLName.Space == "http://www.w3.org/2005/Atom" {
			selfLink = l.Href
		}
	}
	if channelLink != "https://ble.ir/ara7698" {
		t.Errorf("channel link = %q", channelLink)
	}
	if selfLink != "http://localhost:8080/?uid=1423188532" {
		t.Errorf("atom self link = %q", selfLink)
	}
	if len(parsed.Channel.Items) != 2 {
		t.Fatalf("got %d items, want 2 (deleted message should be skipped)", len(parsed.Channel.Items))
	}

	first := parsed.Channel.Items[0]
	if first.Title != "Nice photo" {
		t.Errorf("first item title = %q", first.Title)
	}
	if first.Creator != "Sajjad" {
		t.Errorf("first item dc:creator = %q", first.Creator)
	}
	if first.Enclosure == nil {
		t.Fatalf("expected enclosure on photo item")
	}
	if !strings.Contains(first.Enclosure.URL, "/media?") || first.Enclosure.Type != "image/jpeg" || first.Enclosure.Length != 12345 {
		t.Errorf("unexpected enclosure: %+v", first.Enclosure)
	}
	if !strings.Contains(first.Description, "<blockquote>") || !strings.Contains(first.Description, "Original quoted text") {
		t.Errorf("expected quoted blockquote in description: %s", first.Description)
	}

	second := parsed.Channel.Items[1]
	if second.Title != "سلام سجاد" {
		t.Errorf("second item title = %q", second.Title)
	}
	if !strings.Contains(second.Description, "👍 2") {
		t.Errorf("expected reactions in description: %s", second.Description)
	}
	if strings.ContainsRune(second.Description, 0) {
		t.Errorf("null byte was not stripped from XML")
	}
}
