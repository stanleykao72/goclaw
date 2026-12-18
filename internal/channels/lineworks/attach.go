package lineworks

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/hostpaths"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

const (
	maxAttachmentBytes = 20 << 20
	// Per request: the files one question may bring back.
	maxRequestFiles = 5
	maxRequestBytes = 50 << 20
	// defaultFilesTimeout bounds all uploads of one outbound message.
	defaultFilesTimeout = 90 * time.Second
	sentFileTTL         = 10 * time.Minute

	noticeSendFailed = "（這個檔案無法傳送。）"
	noticeSomeFailed = "（有 %d 個檔案無法傳送。）"
	noticeMoreFiles  = "（還有 %d 個檔案沒有送出。）"
	noticeNotSent    = "（提醒：提到的檔案這次沒有送出，需要的話請叫我再傳一次。）"
	genericFileName  = "檔案"
)

var (
	// LINE WORKS refuses these by default.
	blockedExt = map[string]bool{".bat": true, ".cmd": true, ".com": true, ".cpl": true, ".exe": true,
		".scr": true, ".js": true, ".vbs": true, ".wsf": true, ".hta": true}
	imageExt = map[string]bool{".png": true, ".jpg": true, ".jpeg": true}
	textExt  = map[string]bool{".txt": true, ".md": true, ".csv": true, ".log": true}
)

// attachmentSender is the upload capability of the client.
type attachmentSender interface {
	SendAttachment(ctx context.Context, userID, channelID, name string, data []byte, image bool) error
}

// outboundFile is a local file that passed the gate. data was read from the
// same open handle that was checked.
type outboundFile struct {
	name string // shown to the user
	ext  string
	data []byte
}

// sentState is what one asker's current request has already received.
type sentState struct {
	mu    sync.Mutex
	at    time.Time
	files map[string][32]byte // resolved path -> content sent
	count int
	bytes int
}

// isRemote reports whether a media URL is a web address rather than a local file.
func isRemote(u string) bool {
	return strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")
}

// resolvedPath is the one name a file is known by. The last element is not
// followed: a link there is refused by the gate.
func resolvedPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if parent, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		return filepath.Join(parent, filepath.Base(abs))
	}
	return abs
}

// openAttachment is the one place that decides whether a local file may be sent
// to a conversation. Policy by file kind or recipient belongs here.
func (c *Channel) openAttachment(m bus.MediaAttachment) (*outboundFile, error) {
	if m.Root == "" {
		return nil, errors.New("no conversation directory")
	}
	root, err := filepath.EvalSymlinks(m.Root)
	if err != nil {
		return nil, errors.New("conversation directory unavailable")
	}
	rel, err := filepath.Rel(root, resolvedPath(m.URL))
	if err != nil || !filepath.IsLocal(rel) {
		return nil, errors.New("outside the conversation directory")
	}

	// os.Root refuses to follow anything out of the directory, even if a parent
	// is swapped for a link after the check above.
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, errors.New("conversation directory unavailable")
	}
	defer dir.Close()
	if li, err := dir.Lstat(rel); err != nil || !li.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	f, err := dir.OpenFile(rel, os.O_RDONLY|tools.NonBlocking, 0)
	if err != nil {
		return nil, errors.New("cannot open")
	}
	defer f.Close()
	// Everything below is about this handle.
	if err := tools.CheckSingleRegular(f); err != nil {
		return nil, err
	}

	// Judged by the name the recipient gets, which a system may trim further.
	name := displayName(rel)
	ext := strings.ToLower(filepath.Ext(strings.TrimRightFunc(name, func(r rune) bool {
		return r == '.' || unicode.IsSpace(r)
	})))
	if blockedExt[ext] {
		return nil, errors.New("blocked extension")
	}
	if info, err := f.Stat(); err != nil || info.Size() > maxAttachmentBytes {
		return nil, errors.New("too large")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxAttachmentBytes+1))
	if err != nil || len(data) > maxAttachmentBytes {
		return nil, errors.New("unreadable or too large")
	}
	return &outboundFile{name: name, ext: ext, data: data}, nil
}

// displayName is the file name alone, without control characters.
func displayName(path string) string {
	name := strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, filepath.Base(path)))
	if name == "" || name == "." {
		return genericFileName
	}
	return name
}

// textFallback returns the content of a short plain-text file.
func (f *outboundFile) textFallback() (string, bool) {
	if !textExt[f.ext] || !utf8.Valid(f.data) || strings.TrimSpace(string(f.data)) == "" {
		return "", false
	}
	text := strings.TrimSpace(string(f.data))
	_, dropped := numberedChunks(text, chunkLength, maxSendChunks)
	return text, dropped == 0
}

// upload sends one gated file. Logs carry neither content nor path.
func (c *Channel) upload(ctx context.Context, chatID, userID, channelID string, f *outboundFile) error {
	err := errors.New("client cannot send files")
	if sender, ok := c.client.(attachmentSender); ok {
		image := imageExt[f.ext]
		err = sender.SendAttachment(ctx, userID, channelID, f.name, f.data, image)
		if err != nil && isAuthError(err) {
			c.client.InvalidateToken()
			err = sender.SendAttachment(ctx, userID, channelID, f.name, f.data, image)
		}
	}
	if err != nil {
		slog.Warn("LINEWORKS: file not sent", "chatID", chatID, "ext", f.ext, "bytes", len(f.data), "reason", err)
		return err
	}
	slog.Info("LINEWORKS: file sent", "chatID", chatID, "ext", f.ext, "bytes", len(f.data))
	return nil
}

// sendFiles sends the local files of one message, one in memory at a time, and
// returns the notices about those that did not go out. say sends a text;
// announce, if set, runs once before the first file that is really going.
func (c *Channel) sendFiles(ctx context.Context, chatID, userID, channelID string, state *sentState,
	media []bus.MediaAttachment, say func(string) error, announce func()) []string {
	state.mu.Lock()
	defer state.mu.Unlock()
	uploadCtx, cancel := context.WithTimeout(ctx, c.filesTimeoutOrDefault())
	defer cancel()

	failed, left := 0, 0
	seen := map[string]bool{}
	for _, m := range media {
		path := resolvedPath(m.URL)
		if seen[path] {
			continue
		}
		seen[path] = true
		if uploadCtx.Err() != nil {
			left++
			continue
		}
		// The count is of paths: a new version keeps its file's place. The
		// total size counts every version.
		_, had := state.files[path]
		if !had && state.count >= maxRequestFiles {
			left++
			continue
		}
		f, err := c.openAttachment(m)
		if err != nil {
			slog.Warn("LINEWORKS: file refused", "chatID", chatID, "reason", err)
			failed++
			continue
		}
		sum := sha256.Sum256(f.data)
		if state.files[path] == sum {
			continue // this request already has it
		}
		if state.bytes+len(f.data) > maxRequestBytes {
			left++
			continue
		}
		if announce != nil {
			announce()
			announce = nil
		}
		if err := c.upload(uploadCtx, chatID, userID, channelID, f); err != nil {
			if text, ok := f.textFallback(); ok {
				chunks, _ := numberedChunks(hideHostPaths(text, []string{m.Root}), chunkLength, maxSendChunks)
				for _, chunk := range chunks {
					if say(chunk) != nil {
						break
					}
				}
				continue
			}
			failed++
			continue
		}
		state.files[path] = sum
		if !had {
			state.count++
		}
		state.bytes += len(f.data)
	}

	var notices []string
	switch {
	case failed == 1:
		notices = append(notices, noticeSendFailed)
	case failed > 1:
		notices = append(notices, fmt.Sprintf(noticeSomeFailed, failed))
	}
	if left > 0 {
		notices = append(notices, fmt.Sprintf(noticeMoreFiles, left))
	}
	return notices
}

func (c *Channel) filesTimeoutOrDefault() time.Duration {
	if c.filesTimeout > 0 {
		return c.filesTimeout
	}
	return defaultFilesTimeout
}

// mentionTag is anything LINE WORKS could read as a mention.
var mentionTag = regexp.MustCompile(`(?i)<([\s\p{Z}\p{Cf}]*/?[\s\p{Z}\p{Cf}]*m(?:[\s\p{Z}\p{Cf}/>]|$))`)

// fileRefs are the MEDIA: references that look like files: "MEDIA:news" in a
// sentence is left alone.
func fileRefs(text, root string) []hostpaths.MediaRef {
	return slices.DeleteFunc(hostpaths.MediaRefs(text, root), func(r hostpaths.MediaRef) bool {
		return !strings.ContainsAny(r.Path, "./~")
	})
}

// hideHostPaths applies the shared path rules. The channel sends files itself,
// so a MEDIA: marker left in text is taken out with its path.
func hideHostPaths(text string, roots []string) string {
	var root string
	if len(roots) > 0 {
		root = roots[0]
	}
	refs := fileRefs(text, root)
	for _, r := range slices.Backward(refs) {
		text = text[:r.Start] + hostpaths.Placeholder + text[r.End:]
	}
	return hostpaths.Hide(text, roots)
}

// mediaRefs lists the files that MEDIA: markers in text point at.
func mediaRefs(text, root string) []string {
	var out []string
	for _, r := range fileRefs(text, root) {
		p := r.Path
		if !filepath.IsAbs(p) && root != "" {
			p = filepath.Join(root, p)
		}
		out = append(out, p)
	}
	return out
}

// plainText keeps text that the channel did not write from mentioning anyone.
func plainText(text string) string { return mentionTag.ReplaceAllString(text, "＜$1") }

func sentKey(chatID, asker string) string { return chatID + "\x00" + asker }

// requestState returns what asker's current request has received.
func (c *Channel) requestState(chatID, asker string) *sentState {
	fresh := &sentState{at: time.Now(), files: map[string][32]byte{}}
	v, loaded := c.sentFiles.LoadOrStore(sentKey(chatID, asker), fresh)
	state := v.(*sentState)
	// A named asker's record lasts until they ask again, however long the run
	// takes. Without one nothing else would ever reset it.
	if loaded && asker == "" && time.Since(state.at) >= sentFileTTL {
		c.sentFiles.Store(sentKey(chatID, asker), fresh)
		return fresh
	}
	return state
}

// forgetSent starts a new request from asker: files sent for an earlier one do
// not count for it. Other people in the chat keep theirs.
func (c *Channel) forgetSent(chatID, asker string) { c.sentFiles.Delete(sentKey(chatID, asker)) }

// newRequest records that asker's question is going to the agent.
func (c *Channel) newRequest(chatID, asker string) {
	c.forgetSent(chatID, asker)
	c.lastAsker.Store(chatID, asker)
}

// unsent reports whether any of the mentioned files is not among those this
// chat has received for its current requests.
func (c *Channel) unsent(chatID string, mentioned []string) bool {
	for _, p := range mentioned {
		path, found := resolvedPath(p), false
		c.sentFiles.Range(func(k, v any) bool {
			if key, _ := k.(string); strings.HasPrefix(key, chatID+"\x00") {
				state := v.(*sentState)
				state.mu.Lock()
				_, found = state.files[path]
				state.mu.Unlock()
			}
			return !found
		})
		if !found {
			return true
		}
	}
	return false
}
