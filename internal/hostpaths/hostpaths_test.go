package hostpaths

import "testing"

func TestHide(t *testing.T) {
	t.Setenv("HOME", "/home/user")
	t.Setenv("GOCLAW_DATA_DIR", "/app/data")
	t.Setenv("GOCLAW_WORKSPACE", "")
	const p = Placeholder
	extra := []string{"/srv/work/room-1"}
	for in, want := range map[string]string{
		// Not this host's directories: untouched.
		"rm -rf /tmp/cache/*":                                     "rm -rf /tmp/cache/*",
		"cp /tmp/a/x.conf /opt/x.conf":                            "cp /tmp/a/x.conf /opt/x.conf",
		"GET /Users/{id}/groups":                                  "GET /Users/{id}/groups",
		"把公鑰放到 ~/.ssh/authorized_keys":                            "把公鑰放到 ~/.ssh/authorized_keys",
		`C:\Users\user\a.txt 與 /home/userx`:                       `C:\Users\user\a.txt 與 /home/userx`,
		"看 https://example.com/home/user/a 與 /srv/work/room-10/b": "看 https://example.com/home/user/a 與 /srv/work/room-10/b",
		"MEDIA:/home/user/out/x.png":                              "MEDIA:/home/user/out/x.png",
		"[頁面](/web/content/1)、2026/12/18、A/B":                     "[頁面](/web/content/1)、2026/12/18、A/B",
		// This host's: the whole path, and the directory itself.
		"目前工作目錄是 /srv/work/room-1":             "目前工作目錄是 " + p,
		"在 /srv/work/room-1/ 裡":                "在 " + p + " 裡",
		"帳號目錄 /home/user。":                     "帳號目錄 " + p + "。",
		"檔案/home/user/a.txt的單價是3/4元":           "檔案" + p + "的單價是3/4元",
		"把/home/user/a.txt與/app/data/b.txt合併":  "把" + p + "與" + p + "合併",
		"看 /app/data/hub/lineworks-甲組/x.csv":   "看 " + p,
		"-I/home/user/include/x":               "-I" + p,
		"清掉 ~/work 嗎；看 /home/user/a/*":         "清掉 ~/work 嗎；看 " + p + "/*",
		"FILE:///home/user/a.md 好了":            p + " 好了",
		"[清單](file:///home/user/l.txt) 好了":     "清單 好了",
		"[/home/user/a.txt](/home/user/a.txt)": p,
	} {
		if got := Hide(in, extra); got != want {
			t.Errorf("Hide(%q) = %q, want %q", in, got, want)
		}
	}
}

// A one-level root counts only where a path starts; longer roots everywhere.
func TestHideShortRoots(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	t.Setenv("GOCLAW_DATA_DIR", "/data")
	t.Setenv("GOCLAW_WORKSPACE", "/app")
	const p = Placeholder
	for in, want := range map[string]string{
		"src/app/page.tsx":   "src/app/page.tsx",
		"example.com/data/x": "example.com/data/x",
		"看 /app/x":           "看 " + p,
		"file:///data/x":     p,
		"-I/home/u/include":  "-I" + p,
		"//home/u/x":         "/" + p,
		"見./home/u/x":        "見." + p,
	} {
		if got := Hide(in, nil); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}
