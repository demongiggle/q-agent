package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"

	"q-agent/internal/platform"
	"q-agent/internal/state"
)

type uploadOutcome int

const (
	unknownUpload uploadOutcome = iota
	rejectedUpload
	deliveredUpload
)

func (c *Client) deliverUpload(ctx context.Context, s *state.Store, r state.Reply) error {
	u := *r.Upload
	result := unknownUpload
	if !u.Attempted {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.BeginUpload(r.ID); err != nil {
			return err
		}
		data, err := s.UploadBytes(r.ID, u)
		if err != nil {
			result = rejectedUpload
		} else {
			result = c.postUpload(ctx, r.Route, u, data)
		}
	}
	var notice string
	switch result {
	case unknownUpload:
		notice = "無法確認附件「" + Escape(u.Name) + "」是否送達，請先核對聊天室。為避免重複傳送，未自動重試。"
	case rejectedUpload:
		notice = "附件「" + Escape(u.Name) + "」傳送失敗，請確認檔案後再試。"
		return s.RejectUpload(r.ID, notice)
	}
	return s.FinishUpload(r.ID, notice)
}

func (c *Client) postUpload(ctx context.Context, m platform.Message, u state.Upload, data []byte) uploadOutcome {
	method := map[string]string{"document": "sendDocument", "photo": "sendPhoto", "audio": "sendAudio", "video": "sendVideo"}[u.Kind]
	if method == "" {
		return rejectedUpload
	}
	var header bytes.Buffer
	w := multipart.NewWriter(&header)
	w.WriteField("chat_id", fmt.Sprint(m.ChatID))
	if m.TopicID != 0 {
		w.WriteField("message_thread_id", fmt.Sprint(m.TopicID))
	}
	if u.Caption != "" {
		w.WriteField("caption", u.Caption)
	}
	if _, err := w.CreateFormFile(u.Kind, u.Name); err != nil {
		return rejectedUpload
	}
	split := header.Len()
	if err := w.Close(); err != nil {
		return rejectedUpload
	}
	body := io.MultiReader(bytes.NewReader(header.Bytes()[:split]), bytes.NewReader(data), bytes.NewReader(header.Bytes()[split:]))
	req, err := http.NewRequestWithContext(ctx, "POST", c.BaseURL+"/bot"+c.Token+"/"+method, body)
	if err != nil {
		return rejectedUpload
	}
	req.ContentLength = int64(header.Len() + len(data))
	req.Header.Set("Content-Type", w.FormDataContentType())
	client := *c.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return unknownUpload
	}
	defer resp.Body.Close()
	var reply struct {
		OK     bool `json:"ok"`
		Code   int  `json:"error_code"`
		Result struct {
			ID int64 `json:"message_id"`
		} `json:"result"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply) != nil {
		return unknownUpload
	}
	if reply.OK && resp.StatusCode == 200 && reply.Result.ID > 0 {
		return deliveredUpload
	}
	if !reply.OK && reply.Code >= 400 && reply.Code < 500 {
		return rejectedUpload
	}
	return unknownUpload
}
