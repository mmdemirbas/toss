package main

import (
	"os"
	"slices"
	"sync"
	"testing"
)

// TestMain gives every monitor the tests create a stand-in clipboard, so a
// test run never reads or overwrites the clipboard of the machine it runs on
// (pbcopy/osascript on macOS, xclip or wl-copy on Linux).
func TestMain(m *testing.M) {
	newClipboardIO = func() clipboardIO { return &fakeClipboard{} }
	os.Exit(m.Run())
}

// fakeClipboard is an in-memory clipboard holding one kind of content at a time.
type fakeClipboard struct {
	mu        sync.Mutex
	text      string
	imagePath string
	files     []string
}

func (f *fakeClipboard) ReadText() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.text, nil
}

func (f *fakeClipboard) WriteText(content string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.text, f.imagePath, f.files = content, "", nil
	return nil
}

func (f *fakeClipboard) ReadImage() (string, []byte, string, error) {
	return "", nil, "", nil
}

func (f *fakeClipboard) WriteImage(filePath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.text, f.imagePath, f.files = "", filePath, nil
	return nil
}

func (f *fakeClipboard) ReadFiles() ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.files), nil
}

func (f *fakeClipboard) WriteFiles(paths []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.text, f.imagePath, f.files = "", "", slices.Clone(paths)
	return nil
}

func TestClipboardMonitorWritesGoToStandIn(t *testing.T) {
	node := testNode(t)
	fake, ok := node.clipboard.sys.(*fakeClipboard)
	if !ok {
		t.Fatalf("monitor clipboard is %T, want *fakeClipboard", node.clipboard.sys)
	}

	node.clipboard.WriteClipboard("hello from peer")
	if got, _ := fake.ReadText(); got != "hello from peer" {
		t.Errorf("text = %q, want %q", got, "hello from peer")
	}

	paths := []string{"/a.txt", "/b.txt"}
	node.clipboard.WriteClipboardFiles(paths)
	if got, _ := fake.ReadFiles(); !slices.Equal(got, paths) {
		t.Errorf("files = %v, want %v", got, paths)
	}

	node.clipboard.WriteClipboardImageData([]byte("png bytes"), ".png")
	fake.mu.Lock()
	imagePath := fake.imagePath
	fake.mu.Unlock()
	if imagePath == "" {
		t.Error("image write did not reach the stand-in")
	}
}
