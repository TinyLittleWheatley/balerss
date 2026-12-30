package rss

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"html"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	balecommon "github.com/TinyLittleWheatley/balerss/gen/bale/common"
	"github.com/TinyLittleWheatley/balerss/internal/bale"
)

// Options controls RSS feed generation.
type Options struct {
	// SelfURL is the canonical URL of this RSS feed (used for atom:link rel="self").
	SelfURL string
	// BaseURL is the server's public base URL (e.g. "http://localhost:8080") for /media links.
	BaseURL string
	// Now overrides the current time for fallback timestamps (primarily for tests).
	Now func() time.Time
}

type rssDocument struct {
	XMLName xml.Name   `xml:"rss"`
	Version string     `xml:"version,attr"`
	AtomNS  string     `xml:"xmlns:atom,attr"`
	DCNS    string     `xml:"xmlns:dc,attr"`
	Channel rssChannel `xml:"channel"`
}

type rssChannel struct {
	Title         string     `xml:"title"`
	Link          string     `xml:"link"`
	Description   string     `xml:"description"`
	Generator     string     `xml:"generator"`
	LastBuildDate string     `xml:"lastBuildDate,omitempty"`
	AtomLink      *atomLink  `xml:"atom:link,omitempty"`
	Items         []rssItem  `xml:"item"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
	Type string `xml:"type,attr"`
}

type rssItem struct {
	Title       string        `xml:"title"`
	Link        string        `xml:"link,omitempty"`
	Description cdataString   `xml:"description"`
	Creator     string        `xml:"dc:creator,omitempty"`
	PubDate     string        `xml:"pubDate,omitempty"`
	GUID        rssGUID       `xml:"guid"`
	Enclosure   *rssEnclosure `xml:"enclosure,omitempty"`
}

type cdataString struct {
	Value string `xml:",cdata"`
}

type rssGUID struct {
	IsPermaLink bool   `xml:"isPermaLink,attr"`
	Value       string `xml:",chardata"`
}

type rssEnclosure struct {
	URL    string `xml:"url,attr"`
	Length int64  `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}

// Build renders a Bale ChatHistory as a standards-compliant RSS 2.0 XML document.
func Build(chat *bale.ChatHistory, opts Options) ([]byte, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	peer := chat.Peer
	title := strings.TrimSpace(peer.Title)
	if title == "" {
		title = fmt.Sprintf("Bale Chat %d", peer.ID)
	}

	channelLink := fmt.Sprintf("https://web.bale.ai/chat?uid=%d", peer.ID)
	if peer.Nick != "" {
		channelLink = "https://ble.ir/" + url.PathEscape(peer.Nick)
	}

	description := strings.TrimSpace(peer.About)
	if description == "" {
		description = fmt.Sprintf("Messages from %s on Bale", title)
	}

	msgs := make([]*balecommon.Pin, len(chat.Messages))
	copy(msgs, chat.Messages)
	sort.SliceStable(msgs, func(i, j int) bool {
		return msgs[i].GetDate() > msgs[j].GetDate()
	})

	items := make([]rssItem, 0, len(msgs))
	var latestTime time.Time

	for _, m := range msgs {
		if m == nil || m.GetMessage() == nil {
			continue
		}
		if m.GetMessage().GetDeletedMessage() != nil || m.GetMessage().GetEmptyMessage() != nil {
			continue
		}

		msgTime := time.UnixMilli(m.GetDate()).UTC()
		if m.GetDate() > 0 && msgTime.After(latestTime) {
			latestTime = msgTime
		}

		rendered := renderMessage(m, chat, opts.BaseURL)
		itemTitle := buildTitle(rendered.plainText, rendered.fallbackTitle)
		author := resolveAuthor(m, chat)

		item := rssItem{
			Title:       sanitizeXML(itemTitle),
			Link:        channelLink,
			Description: cdataString{Value: sanitizeCDATA(rendered.htmlBody)},
			Creator:     sanitizeXML(author),
			GUID: rssGUID{
				IsPermaLink: false,
				Value:       fmt.Sprintf("bale:%d:%d:%d", peer.ID, m.GetDate(), m.GetRid()),
			},
			Enclosure: rendered.enclosure,
		}
		if m.GetDate() > 0 {
			item.PubDate = msgTime.Format(time.RFC1123Z)
		}
		items = append(items, item)
	}

	if latestTime.IsZero() {
		latestTime = nowFn().UTC()
	}

	ch := rssChannel{
		Title:         sanitizeXML(title),
		Link:          channelLink,
		Description:   sanitizeXML(description),
		Generator:     "balerss",
		LastBuildDate: latestTime.Format(time.RFC1123Z),
		Items:         items,
	}
	if opts.SelfURL != "" {
		ch.AtomLink = &atomLink{
			Href: opts.SelfURL,
			Rel:  "self",
			Type: "application/rss+xml",
		}
	}

	doc := rssDocument{
		Version: "2.0",
		AtomNS:  "http://www.w3.org/2005/Atom",
		DCNS:    "http://purl.org/dc/elements/1.1/",
		Channel: ch,
	}

	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode rss xml: %w", err)
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

type renderedMessage struct {
	plainText     string
	fallbackTitle string
	htmlBody      string
	enclosure     *rssEnclosure
}

func renderMessage(pin *balecommon.Pin, chat *bale.ChatHistory, baseURL string) renderedMessage {
	var bodyParts []string

	if q := pin.GetQuotedMessage(); q != nil {
		qText := extractPlainSummary(q.GetQuotedMessageContent())
		qAuthor := formatUser(q.GetSenderUserId(), q.GetAuthorSign().GetValue(), chat.Users)
		if qText != "" || qAuthor != "" {
			var qb strings.Builder
			qb.WriteString("<blockquote>")
			if qAuthor != "" {
				qb.WriteString("<strong>")
				qb.WriteString(html.EscapeString(qAuthor))
				qb.WriteString("</strong>")
				if qText != "" {
					qb.WriteString("<br/>")
				}
			}
			if qText != "" {
				qb.WriteString(formatHTMLText(truncateRunes(qText, 300)))
			}
			qb.WriteString("</blockquote>")
			bodyParts = append(bodyParts, qb.String())
		}
	}

	res := renderOriginalMessage(pin.GetMessage(), baseURL)
	if res.htmlBody != "" {
		bodyParts = append(bodyParts, res.htmlBody)
	}

	if reactions := pin.GetReactions(); len(reactions) > 0 {
		var rParts []string
		for _, r := range reactions {
			code := strings.TrimSpace(r.GetCode())
			if code == "" {
				continue
			}
			count := r.GetCardinality().GetValue()
			if count == 0 {
				count = int64(len(r.GetUsers()))
			}
			if count > 0 {
				rParts = append(rParts, fmt.Sprintf("%s %d", code, count))
			} else {
				rParts = append(rParts, code)
			}
		}
		if len(rParts) > 0 {
			bodyParts = append(bodyParts, "<p><small>"+html.EscapeString(strings.Join(rParts, " · "))+"</small></p>")
		}
	}

	res.htmlBody = strings.Join(bodyParts, "\n")
	if res.htmlBody == "" {
		res.htmlBody = "<p>" + html.EscapeString(res.fallbackTitle) + "</p>"
	}
	return res
}

func renderOriginalMessage(om *balecommon.OriginalMessage, baseURL string) renderedMessage {
	if om == nil {
		return renderedMessage{fallbackTitle: "[Empty message]"}
	}

	if tm := om.GetTemplateMessage(); tm != nil {
		res := renderOriginalMessage(tm.GetGeneralMessage(), baseURL)
		var btns []string
		for _, b := range tm.GetBtnList() {
			if t := strings.TrimSpace(b.GetText()); t != "" {
				btns = append(btns, t)
			}
		}
		if ik := tm.GetInlineKeyboardMarkup(); ik != nil {
			for _, row := range ik.GetListOfInlineList() {
				for _, btn := range row.GetInlineList() {
					if t := strings.TrimSpace(btn.GetText()); t != "" {
						if u := strings.TrimSpace(btn.GetUrl().GetValue()); u != "" {
							btns = append(btns, fmt.Sprintf(`<a href="%s">%s</a>`, html.EscapeString(u), html.EscapeString(t)))
						} else {
							btns = append(btns, html.EscapeString(t))
						}
					}
				}
			}
		}
		if len(btns) > 0 {
			res.htmlBody += "\n<p>Buttons: " + strings.Join(btns, " | ") + "</p>"
		}
		return res
	}
	if pm := om.GetProtectedMessage(); pm != nil && pm.GetMessage() != nil {
		return renderOriginalMessage(pm.GetMessage(), baseURL)
	}
	if sm := om.GetStreamedMessage(); sm != nil && sm.GetMessage() != nil {
		return renderOriginalMessage(sm.GetMessage(), baseURL)
	}
	if bm := om.GetBoughtPremiumMessage(); bm != nil && bm.GetOriginalMessage() != nil {
		return renderOriginalMessage(bm.GetOriginalMessage(), baseURL)
	}
	if tmr := om.GetTemplateMessageResponse(); tmr != nil {
		if tmr.GetMessage() != nil {
			return renderOriginalMessage(tmr.GetMessage(), baseURL)
		}
		txt := strings.TrimSpace(tmr.GetTmrMessage())
		return renderedMessage{
			plainText:     txt,
			fallbackTitle: "[Template response]",
			htmlBody:      "<p>" + formatHTMLText(txt) + "</p>",
		}
	}

	if tm := om.GetTextMessage(); tm != nil {
		return renderTextMessage(tm)
	}

	if ltm := om.GetLongTextMessage(); ltm != nil {
		txt := ltm.GetText()
		var sb strings.Builder
		if txt != "" {
			sb.WriteString("<p>")
			sb.WriteString(formatHTMLText(txt))
			sb.WriteString("</p>")
		}
		if u := strings.TrimSpace(ltm.GetUrl().GetValue()); u != "" {
			sb.WriteString(fmt.Sprintf(`<p><a href="%s">%s</a></p>`, html.EscapeString(u), html.EscapeString(u)))
		}
		return renderedMessage{
			plainText:     txt,
			fallbackTitle: "[Long message]",
			htmlBody:      sb.String(),
		}
	}

	if dm := om.GetDocumentMessage(); dm != nil {
		return renderDocumentMessage(dm, baseURL)
	}

	if poll := om.GetPollMessage(); poll != nil {
		votes := make(map[int32]int32)
		if res := poll.GetResult(); res != nil {
			for _, or := range res.GetOptionResults() {
				votes[or.GetOptionId()] = or.GetVotesCount()
			}
		}
		var sb strings.Builder
		sb.WriteString("<p><strong>Poll: ")
		sb.WriteString(html.EscapeString(poll.GetQuestion()))
		sb.WriteString("</strong></p><ul>")
		for _, opt := range poll.GetOptions() {
			sb.WriteString("<li>")
			sb.WriteString(html.EscapeString(opt.GetText()))
			if v, ok := votes[opt.GetId()]; ok && v > 0 {
				sb.WriteString(fmt.Sprintf(" (%d votes)", v))
			}
			sb.WriteString("</li>")
		}
		sb.WriteString("</ul>")
		return renderedMessage{
			plainText:     "Poll: " + poll.GetQuestion(),
			fallbackTitle: "[Poll]",
			htmlBody:      sb.String(),
		}
	}

	if om.GetStickerMessage() != nil || om.GetAnimatedStickerMessage() != nil {
		return renderedMessage{
			fallbackTitle: "[Sticker]",
			htmlBody:      "<p>[Sticker]</p>",
		}
	}

	if lm := om.GetLiveMessage(); lm != nil {
		var sb strings.Builder
		sb.WriteString("<p>[Live Stream]")
		if lm.GetLink() != "" {
			sb.WriteString(fmt.Sprintf(` <a href="%s">%s</a>`, html.EscapeString(lm.GetLink()), html.EscapeString(lm.GetLink())))
		}
		sb.WriteString("</p>")
		return renderedMessage{
			plainText:     "Live Stream: " + lm.GetLink(),
			fallbackTitle: "[Live Stream]",
			htmlBody:      sb.String(),
		}
	}

	if cf := om.GetCrowdFundingMessage(); cf != nil {
		txt := strings.TrimSpace(cf.GetTitle() + "\n" + cf.GetDescription())
		return renderedMessage{
			plainText:     txt,
			fallbackTitle: "[Crowdfunding]",
			htmlBody:      "<p><strong>" + html.EscapeString(cf.GetTitle()) + "</strong></p><p>" + formatHTMLText(cf.GetDescription()) + "</p>",
		}
	}

	if sm := om.GetServiceMessage(); sm != nil {
		txt := describeServiceMessage(sm)
		return renderedMessage{
			plainText:     txt,
			fallbackTitle: "[Service message]",
			htmlBody:      "<p><em>" + html.EscapeString(txt) + "</em></p>",
		}
	}

	if st := om.GetStory(); st != nil {
		return renderedMessage{
			fallbackTitle: "[Story]",
			htmlBody:      "<p>[Story]</p>",
		}
	}

	if pm := om.GetPremiumMessage(); pm != nil {
		if pm.GetPreview() != nil {
			res := renderOriginalMessage(pm.GetPreview(), baseURL)
			res.htmlBody = "<p><em>[Premium content]</em></p>" + res.htmlBody
			return res
		}
		return renderedMessage{fallbackTitle: "[Premium content]", htmlBody: "<p>[Premium content]</p>"}
	}
	if pm := om.GetNewPremiumMessage(); pm != nil {
		if pm.GetPreview() != nil {
			res := renderOriginalMessage(pm.GetPreview(), baseURL)
			res.htmlBody = "<p><em>[Premium content]</em></p>" + res.htmlBody
			return res
		}
		return renderedMessage{fallbackTitle: "[Premium content]", htmlBody: "<p>[Premium content]</p>"}
	}
	if om.GetGiftPacketMessage() != nil || om.GetGoldGiftPacketMessage() != nil {
		return renderedMessage{fallbackTitle: "[Gift packet]", htmlBody: "<p>[Gift packet]</p>"}
	}
	if om.GetBankMessage() != nil || om.GetPurchaseMessage() != nil || om.GetOrderMessage() != nil {
		return renderedMessage{fallbackTitle: "[Payment / Bank message]", htmlBody: "<p>[Payment / Bank message]</p>"}
	}
	if jm := om.GetJsonMessage(); jm != nil {
		return renderedMessage{
			plainText:     jm.GetRawJson(),
			fallbackTitle: "[JSON message]",
			htmlBody:      "<pre>" + html.EscapeString(jm.GetRawJson()) + "</pre>",
		}
	}

	return renderedMessage{
		fallbackTitle: "[Unsupported message]",
		htmlBody:      "<p>[Unsupported message]</p>",
	}
}

func renderTextMessage(tm *balecommon.TextMessage) renderedMessage {
	txt := tm.GetText()
	var sb strings.Builder
	if txt != "" {
		sb.WriteString("<p>")
		sb.WriteString(formatHTMLText(txt))
		sb.WriteString("</p>")
	}

	if ext := tm.GetExt(); ext != nil {
		if mod := ext.GetTextModernMessage(); mod != nil {
			if mt := mod.GetText().GetValue(); mt != "" && mt != txt {
				if txt == "" {
					txt = mt
				}
				sb.WriteString("<p>")
				sb.WriteString(formatHTMLText(mt))
				sb.WriteString("</p>")
			}
			for _, att := range mod.GetAttaches() {
				sb.WriteString("<blockquote>")
				if t := att.GetTitle().GetValue(); t != "" {
					if u := att.GetTitleUrl().GetValue(); u != "" {
						sb.WriteString(fmt.Sprintf(`<p><a href="%s"><strong>%s</strong></a></p>`, html.EscapeString(u), html.EscapeString(t)))
					} else {
						sb.WriteString("<p><strong>" + html.EscapeString(t) + "</strong></p>")
					}
				}
				if at := att.GetText().GetValue(); at != "" {
					sb.WriteString("<p>" + formatHTMLText(at) + "</p>")
				}
				sb.WriteString("</blockquote>")
			}
		}
		if lp := ext.GetTextLinkPreview().GetLinkPreview().GetOpenGraphObject(); lp != nil {
			if lp.GetTitle() != "" || lp.GetDescription() != "" {
				sb.WriteString("<blockquote>")
				if lp.GetTitle() != "" {
					if lp.GetUrl() != "" {
						sb.WriteString(fmt.Sprintf(`<p><a href="%s"><strong>%s</strong></a></p>`, html.EscapeString(lp.GetUrl()), html.EscapeString(lp.GetTitle())))
					} else {
						sb.WriteString("<p><strong>" + html.EscapeString(lp.GetTitle()) + "</strong></p>")
					}
				}
				if lp.GetDescription() != "" {
					sb.WriteString("<p>" + formatHTMLText(lp.GetDescription()) + "</p>")
				}
				sb.WriteString("</blockquote>")
			}
		}
	}

	return renderedMessage{
		plainText:     txt,
		fallbackTitle: "[Message]",
		htmlBody:      sb.String(),
	}
}

func renderDocumentMessage(dm *balecommon.DocumentMessage, baseURL string) renderedMessage {
	caption := ""
	if dm.GetCaption() != nil {
		caption = dm.GetCaption().GetText()
	}

	mimeType := strings.TrimSpace(dm.GetMimeType())
	name := strings.TrimSpace(dm.GetName())
	kindLabel := "File"
	isImage := strings.HasPrefix(mimeType, "image/")

	if ext := dm.GetExt(); ext != nil {
		switch {
		case ext.GetDocumentExPhoto() != nil:
			kindLabel = "Photo"
			isImage = true
			if mimeType == "" {
				mimeType = "image/jpeg"
			}
		case ext.GetDocumentExVideo() != nil:
			kindLabel = "Video"
			if mimeType == "" {
				mimeType = "video/mp4"
			}
		case ext.GetDocumentExVoice() != nil:
			kindLabel = "Voice message"
			if mimeType == "" {
				mimeType = "audio/ogg"
			}
		case ext.GetDocumentExAudio() != nil:
			kindLabel = "Audio"
			if mimeType == "" {
				mimeType = "audio/mpeg"
			}
		case ext.GetDocumentExGif() != nil:
			kindLabel = "GIF"
			if mimeType == "" {
				mimeType = "image/gif"
			}
		}
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	mediaURL := buildMediaURL(baseURL, dm.GetFileId(), dm.GetAccessHash(), dm.GetFileStorageVersion().GetValue())
	var enc *rssEnclosure
	if mediaURL != "" && dm.GetFileId() != 0 {
		enc = &rssEnclosure{
			URL:    mediaURL,
			Length: int64(dm.GetFileSize()),
			Type:   mimeType,
		}
	}

	var sb strings.Builder
	if mediaURL != "" {
		if isImage {
			sb.WriteString(fmt.Sprintf(`<p><img src="%s" alt="%s"/></p>`, html.EscapeString(mediaURL), html.EscapeString(name)))
		} else {
			label := name
			if label == "" {
				label = kindLabel
			}
			sb.WriteString(fmt.Sprintf(`<p><a href="%s">[%s: %s]</a></p>`, html.EscapeString(mediaURL), html.EscapeString(kindLabel), html.EscapeString(label)))
		}
	} else {
		label := kindLabel
		if name != "" {
			label += ": " + name
		}
		sb.WriteString("<p>[" + html.EscapeString(label) + "]</p>")
	}

	if voice := dm.GetExt().GetDocumentExVoice(); voice != nil {
		if tr := strings.TrimSpace(voice.GetTranscript().GetValue()); tr != "" {
			sb.WriteString("<p><em>Transcript:</em> " + formatHTMLText(tr) + "</p>")
			if caption == "" {
				caption = tr
			}
		}
	}

	if audio := dm.GetExt().GetDocumentExAudio(); audio != nil {
		var meta []string
		if audio.GetArtist() != "" {
			meta = append(meta, audio.GetArtist())
		}
		if audio.GetTrack() != "" {
			meta = append(meta, audio.GetTrack())
		}
		if len(meta) > 0 {
			sb.WriteString("<p>" + html.EscapeString(strings.Join(meta, " - ")) + "</p>")
			if caption == "" {
				caption = strings.Join(meta, " - ")
			}
		}
	}

	if caption != "" {
		sb.WriteString("<p>" + formatHTMLText(caption) + "</p>")
	}

	fallback := "[" + kindLabel + "]"
	if name != "" {
		fallback = fmt.Sprintf("[%s: %s]", kindLabel, name)
	}

	return renderedMessage{
		plainText:     caption,
		fallbackTitle: fallback,
		htmlBody:      sb.String(),
		enclosure:     enc,
	}
}

func buildMediaURL(baseURL string, fileID, accessHash int64, storageVersion int32) string {
	if baseURL == "" || fileID == 0 {
		return ""
	}
	base := strings.TrimRight(baseURL, "/")
	q := url.Values{}
	q.Set("file_id", strconv.FormatInt(fileID, 10))
	q.Set("access_hash", strconv.FormatInt(accessHash, 10))
	if storageVersion > 0 {
		q.Set("v", strconv.Itoa(int(storageVersion)))
	}
	return base + "/media?" + q.Encode()
}

func describeServiceMessage(sm *balecommon.ServiceMessage) string {
	if t := strings.TrimSpace(sm.GetText()); t != "" {
		return t
	}
	ext := sm.GetExt()
	if ext == nil {
		return "[Service message]"
	}
	switch {
	case ext.GetServiceExChangedTitle() != nil:
		return fmt.Sprintf("Changed title to %q", ext.GetServiceExChangedTitle().GetTitle())
	case ext.GetServiceExChangedAbout() != nil:
		return "Updated chat description"
	case ext.GetServiceExChangedAvatar() != nil:
		return "Updated chat avatar"
	case ext.GetServiceExGroupCreated() != nil:
		return "Created group"
	case ext.GetServiceExUserJoined() != nil:
		return "Joined the chat"
	case ext.GetServiceExUserInvited() != nil:
		return fmt.Sprintf("Invited user %d", ext.GetServiceExUserInvited().GetInvitedUid())
	case ext.GetServiceExUserLeft() != nil:
		return "Left the chat"
	case ext.GetServiceExUserKicked() != nil:
		return fmt.Sprintf("Removed user %d", ext.GetServiceExUserKicked().GetKickedUid())
	case ext.GetServiceExPhoneCall() != nil:
		dur := ext.GetServiceExPhoneCall().GetDuration()
		if dur > 0 {
			return fmt.Sprintf("Call (%ds)", dur)
		}
		return "Call"
	case ext.GetServiceExPhoneMissed() != nil:
		return "Missed call"
	case ext.GetServiceExGroupCallStarted() != nil:
		return "Group call started"
	case ext.GetServiceExGroupCallEnded() != nil:
		return "Group call ended"
	default:
		return "[Service message]"
	}
}

func extractPlainSummary(om *balecommon.OriginalMessage) string {
	if om == nil {
		return ""
	}
	if tm := om.GetTextMessage(); tm != nil {
		return tm.GetText()
	}
	if ltm := om.GetLongTextMessage(); ltm != nil {
		return ltm.GetText()
	}
	if dm := om.GetDocumentMessage(); dm != nil {
		if c := dm.GetCaption().GetText(); c != "" {
			return c
		}
		if dm.GetName() != "" {
			return "[" + dm.GetName() + "]"
		}
		return "[Media]"
	}
	if poll := om.GetPollMessage(); poll != nil {
		return "Poll: " + poll.GetQuestion()
	}
	if sm := om.GetServiceMessage(); sm != nil {
		return describeServiceMessage(sm)
	}
	if tm := om.GetTemplateMessage(); tm != nil {
		return extractPlainSummary(tm.GetGeneralMessage())
	}
	return ""
}

func resolveAuthor(pin *balecommon.Pin, chat *bale.ChatHistory) string {
	return formatUser(pin.GetSenderUid(), pin.GetAuthorSign().GetValue(), chat.Users)
}

func formatUser(uid int32, authorSign string, users map[int32]bale.UserSummary) string {
	if sign := strings.TrimSpace(authorSign); sign != "" {
		return sign
	}
	if u, ok := users[uid]; ok {
		if u.Name != "" && u.Nick != "" {
			return fmt.Sprintf("%s (@%s)", u.Name, u.Nick)
		}
		if u.Name != "" {
			return u.Name
		}
		if u.Nick != "" {
			return "@" + u.Nick
		}
	}
	if uid != 0 {
		return fmt.Sprintf("user:%d", uid)
	}
	return ""
}

func buildTitle(plainText, fallback string) string {
	for _, line := range strings.Split(plainText, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return truncateRunes(line, 100)
		}
	}
	if fallback != "" {
		return fallback
	}
	return "[Message]"
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}

func formatHTMLText(s string) string {
	escaped := html.EscapeString(s)
	return strings.ReplaceAll(escaped, "\n", "<br/>\n")
}

// sanitizeXML removes characters disallowed in XML 1.0 (control chars except \t, \n, \r).
func sanitizeXML(s string) string {
	return strings.Map(func(r rune) rune {
		if r == 0x09 || r == 0x0A || r == 0x0D ||
			(r >= 0x20 && r <= 0xD7FF) ||
			(r >= 0xE000 && r <= 0xFFFD) ||
			(r >= 0x10000 && r <= 0x10FFFF) {
			return r
		}
		return -1
	}, s)
}

func sanitizeCDATA(s string) string {
	s = sanitizeXML(s)
	// CDATA sections cannot contain "]]>".
	return strings.ReplaceAll(s, "]]>", "]]]]><![CDATA[>")
}
