package hostpaths

import (
	"slices"
	"testing"
)

// The caller learns which host paths were spoken of, linked or bare.
func TestHideRefs(t *testing.T) {
	t.Setenv("HOME", "/home/user")
	text, refs := HideRefs("[清單](file:///home/user/w/清單.txt) 與 /home/user/w/報表.csv、~/x；看 /tmp/y", []string{"/home/user"})
	want := []string{"/home/user/w/清單.txt", "/home/user/w/報表.csv"}
	for _, w := range want {
		if !slices.Contains(refs, w) {
			t.Errorf("refs=%q lacks %q (text %q)", refs, w, text)
		}
	}
}

// Full-width punctuation ends a web address; the path after it is still hidden.
func TestHidePathAfterAURL(t *testing.T) {
	t.Setenv("HOME", "/home/user")
	for _, in := range []string{"見https://a.example，/home/user/x.txt", "見https://a.example、/home/user/x.txt", "見https://a.example的/home/user/x.txt"} {
		if got := Hide(in, nil); got == in {
			t.Errorf("left as is: %q", got)
		}
	}
}

// A web address with non-ASCII segments stays as written.
func TestHideLeavesNonASCIIURL(t *testing.T) {
	t.Setenv("HOME", "/home/user")
	const in = "看 https://a.example/文件/說明.html 好了"
	if got := Hide(in, nil); got != in {
		t.Errorf("got %q", got)
	}
}
