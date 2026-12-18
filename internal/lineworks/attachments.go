package lineworks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// attachments.go sends files and images: ask for an upload URL, upload, then
// send a message that names the fileId.
// https://developers.worksmobile.com/en/docs/bot-attachment-create

// uploadHosts are the only hosts that may receive the access token together
// with a file.
var uploadHosts = []string{".worksmobile.com", ".worksapis.com"}

const uploadTimeout = 90 * time.Second

// SendAttachment uploads data as name and sends it to a user, or to a channel
// when channelID is set. image selects an image message over a file message.
func (c *Client) SendAttachment(ctx context.Context, userID, channelID, name string, data []byte, image bool) error {
	var path string
	switch {
	case channelID != "":
		path = fmt.Sprintf("/bots/%s/channels/%s/messages", c.botID, channelID)
	case userID != "":
		path = fmt.Sprintf("/bots/%s/users/%s/messages", c.botID, userID)
	default:
		return errors.New("lineworks: SendAttachment has no recipient")
	}
	fileID, err := c.upload(ctx, name, data)
	if err != nil {
		return err
	}
	kind := "file"
	if image {
		kind = "image"
	}
	body, err := json.Marshal(map[string]any{"content": map[string]string{"type": kind, "fileId": fileID}})
	if err != nil {
		return err
	}
	_, err = c.do(ctx, http.MethodPost, path, body)
	return err
}

func (c *Client) upload(ctx context.Context, name string, data []byte) (string, error) {
	// The bot page lists fileName only; the general upload page also requires fileSize.
	req, err := json.Marshal(map[string]any{"fileName": name, "fileSize": len(data)})
	if err != nil {
		return "", err
	}
	resp, err := c.do(ctx, http.MethodPost, fmt.Sprintf("/bots/%s/attachments", c.botID), req)
	if err != nil {
		return "", err
	}
	var slot struct {
		FileID    string `json:"fileId"`
		UploadURL string `json:"uploadUrl"`
	}
	if err := json.Unmarshal(resp, &slot); err != nil || slot.FileID == "" {
		return "", errors.New("lineworks: attachment response has no fileId")
	}
	if !trustedUploadURL(slot.UploadURL) {
		return "", errors.New("lineworks: upload URL is not a LINE WORKS https address")
	}

	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	_ = form.WriteField("resourceName", name)
	part, err := form.CreateFormFile("Filedata", name)
	if err != nil {
		return "", err
	}
	_, _ = part.Write(data)
	if err := form.Close(); err != nil {
		return "", err
	}

	token, err := c.tokens.Token(ctx)
	if err != nil {
		return "", err
	}
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, slot.UploadURL, &body)
	if err != nil {
		return "", errors.New("lineworks: bad upload request")
	}
	post.Header.Set("Authorization", "Bearer "+token)
	post.Header.Set("Content-Type", form.FormDataContentType())
	post.Header.Set("Content-Length", strconv.Itoa(body.Len()))
	// A redirect would carry the token and file somewhere unchecked.
	client := &http.Client{
		Transport:     c.httpClient.Transport,
		Timeout:       uploadTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	out, err := client.Do(post)
	if err != nil {
		return "", errors.New("lineworks: upload request failed") // the error would name the upload URL
	}
	defer out.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(out.Body, 1<<16))
	if out.StatusCode < 200 || out.StatusCode >= 300 {
		return "", fmt.Errorf("lineworks: upload returned HTTP %d", out.StatusCode)
	}
	return slot.FileID, nil
}

func trustedUploadURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	for _, suffix := range uploadHosts {
		if strings.HasSuffix(strings.ToLower(u.Hostname()), suffix) {
			return true
		}
	}
	return false
}
