package esmithocr

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var threePoints = []ExpectedPoint{{ID: "1", Label: "A1"}, {ID: "2", Label: "A2"}, {ID: "3", Label: "A3"}}

func postMeasure(t *testing.T, h *Handler, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/fr/ocr/measure", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	newMux(h).ServeHTTP(rec, req)
	return rec
}

func measureHandler(calls *int) *Handler {
	h := newTestHandler(nil)
	h.measureRunner = func(_ context.Context, path string, expected []ExpectedPoint) (*MeasureResult, error) {
		*calls++
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
		return &MeasureResult{Items: []MeasuredPoint{{ID: expected[0].ID, Mark: MarkValue, Text: "3650"}}}, nil
	}
	return h
}

func TestMeasureRequest(t *testing.T) {
	image := base64.StdEncoding.EncodeToString(tinyJPEG)
	token := makeToken(testSecret, "7", time.Now().Add(time.Minute).Unix())
	many := make([]ExpectedPoint, maxExpectedPoints+1)
	cases := []struct {
		name   string
		body   map[string]any
		status int
		calls  int
	}{
		{"ok", map[string]any{"image": image, "token": token, "expected": threePoints}, 200, 1},
		{"no token", map[string]any{"image": image, "expected": threePoints}, 401, 0},
		{"forged", map[string]any{"image": image, "token": makeToken("other", "7", time.Now().Add(time.Minute).Unix()), "expected": threePoints}, 401, 0},
		{"expired", map[string]any{"image": image, "token": makeToken(testSecret, "7", 1), "expected": threePoints}, 401, 0},
		{"not an image", map[string]any{"image": base64.StdEncoding.EncodeToString([]byte("text")), "token": token, "expected": threePoints}, 400, 0},
		{"id twice", map[string]any{"image": image, "token": token, "expected": []ExpectedPoint{{ID: "1"}, {ID: "1"}}}, 400, 0},
		{"too many", map[string]any{"image": image, "token": token, "expected": many}, 400, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before, calls := countTempFiles(t), 0
			rec := postMeasure(t, measureHandler(&calls), tc.body)
			if rec.Code != tc.status || calls != tc.calls {
				t.Fatalf("status %d calls %d, want %d %d: %s", rec.Code, calls, tc.status, tc.calls, rec.Body)
			}
			if after := countTempFiles(t); after != before {
				t.Fatalf("temp files leaked: %d -> %d", before, after)
			}
		})
	}
}

func TestParseMeasureOutput(t *testing.T) {
	answer := `{"items":[
		{"id":"1","mark":"value","text":"3650","basis":"finish","note":"ok","box":[10,20,30,40]},
		{"id":"2","mark":"value","text":"13 2","unit":"inch","box":[30,20,10,40]},
		{"id":"9","mark":"value","text":"1"}],
		"extra":[{"label":"N1","type":"width","mark":"value","text":"2.4","unit":"m"},{"mark":"blank"}]}`
	wrapped, _ := json.Marshal(map[string]string{"result": "```json\n" + answer + "\n```"})
	for _, raw := range [][]byte{[]byte(answer), wrapped} {
		res, ok := parseMeasureOutput(raw, threePoints)
		if !ok || len(res.Items) != 3 || len(res.Extra) != 1 {
			t.Fatalf("got %+v ok=%v", res, ok)
		}
		if p := res.Items[0]; p.Mark != MarkValue || p.Text != "3650" || p.Basis != "finish" || len(p.Box) != 4 {
			t.Fatalf("readable value lost: %+v", p)
		}
		// not a number, and a point the model left out: never a value
		if p := res.Items[1]; p.Mark != MarkUnclear || p.Text != "" || p.Unit != "" || p.Box != nil {
			t.Fatalf("bad number kept: %+v", p)
		}
		if p := res.Items[2]; p.Mark != MarkUnclear || p.ID != "3" {
			t.Fatalf("missing point: %+v", p)
		}
		if p := res.Extra[0]; p.Text != "2.4" || p.Unit != "m" || p.Type != "" {
			t.Fatalf("extra: %+v", p)
		}
	}
	for _, raw := range []string{"", "sorry", `{"total":1}`, `{"items":"x"}`} {
		if res, ok := parseMeasureOutput([]byte(raw), threePoints); ok {
			t.Fatalf("%q accepted: %+v", raw, res)
		}
	}
}

func TestParseMeasureSameIDTwiceIsUnclear(t *testing.T) {
	res, _ := parseMeasureOutput([]byte(`{"items":[{"id":"1","mark":"value","text":"5"},{"id":"1","mark":"value","text":"6"}]}`), threePoints[:1])
	if res.Items[0].Mark != MarkUnclear {
		t.Fatalf("got %+v", res.Items[0])
	}
}

func TestMeasureReadsWithClaudeAndOnlyReads(t *testing.T) {
	t.Setenv(envOCRProvider, "agy")
	t.Setenv("ESMITH_MEASURE_PROVIDER", "agy")
	t.Setenv(envMeasureModel, "")
	cfg := loadMeasureConfig()
	if cfg.Provider != "claude" || cfg.Bin != "claude" {
		t.Fatalf("no setting may send the sheets to another provider: %+v", cfg)
	}
	args := buildMeasureSpec(cfg, "p", "/tmp/x").Args
	if at := slices.Index(args, "--tools"); at < 0 || args[at+1] != "Read" {
		t.Fatalf("args %v", args)
	}
	// a rule for Read would open every file of the server
	for _, never := range []string{"--allowedTools", "--dangerously-skip-permissions", "bypassPermissions"} {
		if slices.Contains(args, never) {
			t.Fatalf("%s in %v", never, args)
		}
	}
	if !slices.Contains(args, "--no-session-persistence") {
		t.Fatalf("the photo would stay on the server: %v", args)
	}
}

func TestMeasureRunsAloneWithItsPhotoAndWithoutSecrets(t *testing.T) {
	work := t.TempDir()
	// stands in for the CLI: says where it is, what is there and what it knows
	bin := filepath.Join(work, "claude")
	report := filepath.Join(work, "report")
	script := "#!/bin/sh\n{ pwd; ls -A; env; } > " + report + "\necho '{\"items\":[]}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	photo := filepath.Join(work, "photo.jpg")
	if err := os.WriteFile(photo, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envMeasureBin, bin)
	t.Setenv("SOME_GATEWAY_SECRET", "do-not-pass")
	t.Setenv("CLAUDE_CONFIG_DIR", "/kept")
	if res, err := defaultMeasureRunner(t.Context(), photo, threePoints); err != nil || res == nil {
		t.Fatalf("res %v err %v", res, err)
	}
	raw, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	if lines[0] == work || lines[1] != "sheet.jpg" {
		t.Fatalf("not alone with the photo: %q", lines[:3])
	}
	if strings.Contains(string(raw), "do-not-pass") || !slices.Contains(lines, "CLAUDE_CONFIG_DIR=/kept") {
		t.Fatalf("environment: %s", raw)
	}
	if _, err := os.Stat(lines[0]); !os.IsNotExist(err) {
		t.Fatalf("the directory stays: %v", err)
	}
}
