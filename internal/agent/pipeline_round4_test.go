package agent

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/providers"
)

// Every MEDIA: line the reply loses leaves the file it named behind, whole.
func TestRunKeepsTheTargetOfEveryStrippedLine(t *testing.T) {
	for _, name := range []string{"a.pdf", "my report.pdf", "報表（最終）.pdf"} {
		for _, form := range [][2]string{
			{"MEDIA:", ""}, {"MEDIA:", "."}, {"**MEDIA:", "**"}, {"MEDIA:\"", "\""}, {"MEDIA:`", "`"},
			{"MEDIA:(", ")"}, {"MEDIA:<", ">"}, {"![圖](MEDIA:", ")"}, {`{"image":"MEDIA:`, `"}`},
		} {
			var file string
			result, _, _ := round3Run(t, t.TempDir(), false, func(dir string) providers.ChatResponse {
				file = filepath.Join(dir, name)
				os.WriteFile(file, []byte("x"), 0o600)
				return providers.ChatResponse{Content: "好了\n" + form[0] + file + form[1], FinishReason: "stop"}
			})
			resolved, _ := filepath.EvalSymlinks(file)
			if !slices.Equal(result.MentionedFiles, []string{resolved}) {
				t.Errorf("%q%q: %q", form[0]+name, form[1], result.MentionedFiles)
			}
		}
	}
	// Not there: the quotes still say where the name ends. There and relative:
	// the disk does.
	var dirOf string
	result, _, _ := round3Run(t, t.TempDir(), false, func(dir string) providers.ChatResponse {
		dirOf, _ = filepath.EvalSymlinks(dir)
		os.WriteFile(filepath.Join(dir, "my report.pdf"), []byte("x"), 0o600)
		return providers.ChatResponse{Content: "好了\nMEDIA:\"no such file.pdf\"\nMEDIA:my report.pdf", FinishReason: "stop"}
	})
	want := []string{filepath.Join(dirOf, "no such file.pdf"), filepath.Join(dirOf, "my report.pdf")}
	if !slices.Equal(result.MentionedFiles, want) {
		t.Errorf("mentioned=%q want %q", result.MentionedFiles, want)
	}
	result, _, _ = round3Run(t, t.TempDir(), false, func(string) providers.ChatResponse {
		return providers.ChatResponse{Content: "好了\nMEDIA:https://example.com/a.png", FinishReason: "stop"}
	})
	if len(result.MentionedFiles) != 0 {
		t.Errorf("web address: %q", result.MentionedFiles)
	}
}
