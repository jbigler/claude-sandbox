package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var telegramAPI = "https://api.telegram.org" // replaced in tests

var notifyClient = &http.Client{Timeout: 40 * time.Second}

// errRefused means the service will never accept this message.
var errRefused = errors.New("refused")

// postJSON keeps the URL out of errors, because these URLs contain secrets.
func postJSON(u string, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	res, err := notifyClient.Post(u, "application/json", bytes.NewReader(b))
	if err != nil {
		if e := (*url.Error)(nil); errors.As(err, &e) {
			return e.Err
		}
		return errors.New("request failed")
	}
	defer res.Body.Close()
	b, err = io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return err
	}
	if res.StatusCode != 200 {
		err := fmt.Errorf("%s: %.200s", res.Status, b)
		if res.StatusCode == 400 {
			err = fmt.Errorf("%w: %w", errRefused, err)
		}
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

func telegramCall(token, method string, body, out any) error {
	if body == nil {
		body = struct{}{}
	}
	res := struct{ Result any }{out}
	if err := postJSON(telegramAPI+"/bot"+token+"/"+method, body, &res); err != nil {
		return fmt.Errorf("Telegram %s: %w", method, err)
	}
	return nil
}

// waitForCode returns the id of the person who sends code to the bot.
func waitForCode(token, code string, until time.Time) (int64, error) {
	offset := 0
	for time.Now().Before(until) {
		var updates []struct {
			ID      int `json:"update_id"`
			Message struct {
				Text string
				From struct{ ID int64 }
				Chat struct{ Type string }
			}
		}
		if err := telegramCall(token, "getUpdates", map[string]any{"offset": offset, "timeout": 25}, &updates); err != nil {
			return 0, err
		}
		for _, u := range updates {
			offset = u.ID + 1
			if u.Message.Chat.Type == "private" && strings.TrimSpace(u.Message.Text) == code {
				// Confirm it, so the manager doesn't get the code as a message.
				err := telegramCall(token, "getUpdates", map[string]any{"offset": offset, "timeout": 0}, nil)
				return u.Message.From.ID, err
			}
		}
	}
	return 0, errors.New("nobody sent the code in time")
}

// chunks splits text to fit one message: Telegram allows 4096 UTF-16 units.
func chunks(text string) (out []string) {
	r := []rune(strings.TrimSpace(strings.ToValidUTF8(text, "?")))
	for len(r) > 0 {
		n := min(len(r), 2000)
		if c := string(r[:n]); strings.TrimSpace(c) != "" { // refused if sent
			out = append(out, c)
		}
		r = r[n:]
	}
	return
}

// sendChunks returns what is still unsent after an error, so that a retry
// doesn't repeat the parts that arrived.
func sendChunks(text string, send func(string) error) (rest string, err error) {
	list := chunks(text)
	for i, c := range list {
		err := send(c)
		if errors.Is(err, errRefused) {
			fmt.Fprintln(os.Stderr, "ccs: dropped a message:", err)
		} else if err != nil {
			return strings.Join(list[i:], ""), err
		}
	}
	return "", nil
}

func sendTelegram(token, chat, text string) (rest string, err error) {
	return sendChunks(text, func(c string) error {
		return telegramCall(token, "sendMessage", map[string]string{"chat_id": chat, "text": c}, nil)
	})
}

func sendSlack(hook, text string) (rest string, err error) {
	return sendChunks(text, func(c string) error {
		if err := postJSON(hook, map[string]string{"text": c}, nil); err != nil {
			return fmt.Errorf("Slack: %w", err)
		}
		return nil
	})
}

// queueMessage leaves a message for the gate. The rename makes it complete
// before the gate can see it.
func queueMessage(dir, text string) error {
	name := fmt.Sprint(time.Now().UnixNano()) + ".txt"
	tmp := filepath.Join(dir, "."+name)
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, name))
}
