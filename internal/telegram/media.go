package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// Incoming voice notes, photos and files. Voice notes are transcribed by the
// gateway (STT_BASE_URL) and sent to the agent as text; photos, documents
// and audio files are stored in the gateway workspace and the agent is told
// where, so its file skills can open them.

// maxDownloadBytes is the Bot API's own download limit.
const maxDownloadBytes = 20 << 20

var downloadClient = &http.Client{Timeout: 2 * time.Minute}

// hasMedia reports whether msg carries something handleMedia processes.
func hasMedia(msg *tgbotapi.Message) bool {
	return msg.Voice != nil || msg.Audio != nil || len(msg.Photo) > 0 || msg.Document != nil
}

// mediaFile is the one file a message carries.
type mediaFile struct {
	id, name, mime string
	size           int
	voice          bool
}

func pickMedia(msg *tgbotapi.Message) (mediaFile, bool) {
	switch {
	case msg.Voice != nil:
		return mediaFile{id: msg.Voice.FileID, name: "voice.ogg", mime: msg.Voice.MimeType, size: msg.Voice.FileSize, voice: true}, true
	case msg.Audio != nil:
		return mediaFile{id: msg.Audio.FileID, name: nonEmpty(msg.Audio.FileName, "audio"), mime: msg.Audio.MimeType, size: msg.Audio.FileSize}, true
	case msg.Document != nil:
		return mediaFile{id: msg.Document.FileID, name: nonEmpty(msg.Document.FileName, "document"), mime: msg.Document.MimeType, size: msg.Document.FileSize}, true
	case len(msg.Photo) > 0:
		p := msg.Photo[len(msg.Photo)-1] // sizes ascend; the last is the original
		return mediaFile{id: p.FileID, name: "photo.jpg", mime: "image/jpeg", size: p.FileSize}, true
	}
	return mediaFile{}, false
}

func nonEmpty(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func (b *Bot) handleMedia(msg *tgbotapi.Message) {
	if !b.ensureAuthorized(msg) {
		return
	}
	mf, ok := pickMedia(msg)
	if !ok {
		return
	}
	if mf.size > maxDownloadBytes {
		b.send(msg.Chat.ID, fmt.Sprintf("That file is %s; bots can only download up to 20 MB.", humanBytes(int64(mf.size))))
		return
	}
	data, err := b.download(mf.id)
	if err != nil {
		b.send(msg.Chat.ID, "Could not download the file: "+err.Error())
		return
	}
	ns := b.memoryNamespace(msg)
	caption := strings.TrimSpace(msg.Caption)

	if mf.voice {
		text, err := b.agent.Transcribe(mf.name, data)
		if err != nil {
			var ae *apiError
			if errors.As(err, &ae) && ae.Status == http.StatusServiceUnavailable {
				b.send(msg.Chat.ID, "Voice messages are not enabled: the gateway has no speech-to-text backend (STT_BASE_URL).")
				return
			}
			b.send(msg.Chat.ID, "Could not transcribe the voice message: "+err.Error())
			return
		}
		if strings.TrimSpace(text) == "" {
			b.send(msg.Chat.ID, "I couldn't make out any speech in that voice message.")
			return
		}
		b.send(msg.Chat.ID, "🎙 "+truncateRunes(text, 1000))
		b.processAgentText(msg.Chat.ID, ns, text, false)
		return
	}

	path, err := b.agent.UploadFile(fmt.Sprintf("telegram/%d", msg.Chat.ID), mf.name, data)
	if err != nil {
		b.send(msg.Chat.ID, "Could not store the file: "+err.Error())
		return
	}
	b.processAgentText(msg.Chat.ID, ns, filePrompt(caption, path, mf, len(data)), false)
}

// filePrompt is the query sent to the agent for an uploaded file.
func filePrompt(caption, path string, mf mediaFile, size int) string {
	ask := caption
	if ask == "" {
		ask = "I sent you a file. Take a look and tell me briefly what it is."
	}
	mime := mf.mime
	if mime == "" {
		mime = "unknown type"
	}
	return fmt.Sprintf("%s\n\n[Attached file saved in your workspace at %q (%s, %s, original name %q). "+
		"Use the workspace file tools (file_read, pdf_text, csv_query, ...) to open it.]",
		ask, path, mime, humanBytes(int64(size)), mf.name)
}

// download fetches a Telegram file by id, up to maxDownloadBytes.
func (b *Bot) download(fileID string) ([]byte, error) {
	link, err := b.fileURL(fileID)
	if err != nil {
		return nil, errors.New(redact(err.Error(), b.token))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, errors.New("bad file link")
	}
	resp, err := downloadClient.Do(req)
	if err != nil {
		// The link embeds the bot token; drop the URL from the error.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, errors.New(redact(err.Error(), b.token))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("telegram file download: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDownloadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDownloadBytes {
		return nil, errors.New("file exceeds 20 MB")
	}
	return data, nil
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
