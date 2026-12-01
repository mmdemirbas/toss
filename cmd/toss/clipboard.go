package main

import (
	"encoding/base64"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/atotto/clipboard"
)

const (
	clipboardPollInterval = 500 * time.Millisecond
	clipboardMaxTextSize  = 1 << 20  // 1 MB
	clipboardMaxImageSize = 10 << 20 // 10 MB
)

// clipboardIO is the system clipboard as the monitor sees it. Production uses
// systemClipboard; tests replace newClipboardIO so that running them never
// reads or overwrites the clipboard of the machine they run on.
type clipboardIO interface {
	ReadText() (string, error)
	WriteText(content string) error
	ReadImage() (hash string, data []byte, ext string, err error)
	WriteImage(filePath string) error
	ReadFiles() ([]string, error)
	WriteFiles(paths []string) error
}

// systemClipboard talks to the OS clipboard (pbcopy/osascript, xclip, wl-copy).
type systemClipboard struct{}

func (systemClipboard) ReadText() (string, error)                  { return clipboard.ReadAll() }
func (systemClipboard) WriteText(content string) error             { return clipboard.WriteAll(content) }
func (systemClipboard) ReadImage() (string, []byte, string, error) { return readClipboardImage() }
func (systemClipboard) WriteImage(filePath string) error           { return writeClipboardImage(filePath) }
func (systemClipboard) ReadFiles() ([]string, error)               { return readClipboardFiles() }
func (systemClipboard) WriteFiles(paths []string) error            { return writeClipboardFiles(paths) }

// newClipboardIO gives each new monitor its clipboard. Tests swap it in TestMain.
var newClipboardIO = func() clipboardIO { return systemClipboard{} }

// ClipboardMonitor polls the system clipboard for changes and
// optionally creates panes and/or broadcasts updates to peers.
type ClipboardMonitor struct {
	node *Node
	sys  clipboardIO

	mu                   sync.Mutex
	lastText             string
	lastWrittenText      string
	lastImageHash        string
	lastWrittenImageHash string
	lastFileHash         string
	lastWrittenFileHash  string
	imgCheckCounter      int
	running              bool
	stopCh               chan struct{}
}

func NewClipboardMonitor(node *Node) *ClipboardMonitor {
	return &ClipboardMonitor{node: node, sys: newClipboardIO()}
}

// Start begins polling the clipboard. Safe to call multiple times.
func (cm *ClipboardMonitor) Start() {
	cm.mu.Lock()
	if cm.running {
		cm.mu.Unlock()
		return
	}
	cm.running = true
	cm.stopCh = make(chan struct{})

	// Seed with current clipboard content so we don't fire immediately.
	if content, err := cm.sys.ReadText(); err == nil {
		cm.lastText = content
	}
	// Seed image hash (may be slow, but runs once).
	if hash, _, _, err := cm.sys.ReadImage(); err == nil && hash != "" {
		cm.lastImageHash = hash
	}
	// Seed file hash.
	if paths, err := cm.sys.ReadFiles(); err == nil && len(paths) > 0 {
		cm.lastFileHash = hashFilePaths(paths)
	}
	cm.mu.Unlock()

	go cm.pollLoop()
	log.Println("[clipboard] monitor started")
}

// Stop terminates the polling goroutine. Safe to call even when not running.
func (cm *ClipboardMonitor) Stop() {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if !cm.running {
		return
	}
	cm.running = false
	close(cm.stopCh)
	log.Println("[clipboard] monitor stopped")
}

// Restart stops and (if config warrants it) restarts the monitor.
func (cm *ClipboardMonitor) Restart() {
	cm.Stop()
	time.Sleep(50 * time.Millisecond)
	cfg := cm.node.store.GetClipboardConfig()
	if cfg.AutoTab || cfg.SyncEnabled {
		cm.Start()
	}
}

func (cm *ClipboardMonitor) pollLoop() {
	ticker := time.NewTicker(clipboardPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-cm.stopCh:
			return
		case <-ticker.C:
			cm.check()
		}
	}
}

// check is called on every tick and handles both text and image clipboard.
func (cm *ClipboardMonitor) check() {
	text, _ := cm.sys.ReadText()

	cm.mu.Lock()
	textChanged := text != "" && text != cm.lastText && text != cm.lastWrittenText
	// Detect text→image transition: text goes from non-empty to empty.
	textCleared := text == "" && cm.lastText != ""
	cm.imgCheckCounter++
	periodicImageCheck := cm.imgCheckCounter%3 == 0 // every ~1.5 s
	cm.mu.Unlock()

	// ── Text changed ─────────────────────────────────────────────────
	if textChanged {
		cm.mu.Lock()
		cm.lastText = text
		cm.lastWrittenText = "" // user explicitly changed clipboard; clear peer echo gate
		cm.lastImageHash = ""   // clipboard is now text
		cm.lastFileHash = ""    // clipboard is now text
		cm.mu.Unlock()

		if len(text) > clipboardMaxTextSize {
			log.Printf("[clipboard] text too large (%d bytes), skipping", len(text))
			return
		}

		cfg := cm.node.store.GetClipboardConfig()
		if cfg.AutoTab {
			cm.node.createClipboardPane(text)
		}
		if cfg.SyncEnabled {
			cm.node.broadcastClipboardContent(ClipboardPayload{Content: text})
		}
		return
	}

	// ── File or Image check (on text-cleared or periodic) ──────
	// Check files first: a copied file may also have an image preview
	// on the clipboard (macOS), so file detection takes priority.
	if textCleared || periodicImageCheck {
		if !cm.handleFileCheck(text) {
			cm.handleImageCheck(text)
		}
	}
}

func (cm *ClipboardMonitor) handleImageCheck(currentText string) {
	imgHash, imgData, ext, err := cm.sys.ReadImage()
	if err != nil || imgHash == "" || len(imgData) == 0 {
		// No image – just track the text value.
		if currentText == "" {
			cm.mu.Lock()
			cm.lastText = ""
			cm.mu.Unlock()
		}
		return
	}

	cm.mu.Lock()
	if imgHash == cm.lastImageHash || imgHash == cm.lastWrittenImageHash {
		cm.lastText = currentText
		cm.mu.Unlock()
		return
	}
	cm.lastImageHash = imgHash
	cm.lastText = currentText
	cm.lastFileHash = "" // clipboard is now image
	cm.mu.Unlock()

	if len(imgData) > clipboardMaxImageSize {
		log.Printf("[clipboard] image too large (%d bytes), skipping", len(imgData))
		return
	}

	log.Printf("[clipboard] detected image (%d bytes, %s)", len(imgData), ext)

	cfg := cm.node.store.GetClipboardConfig()

	// autoTab: store image file and create a markdown pane (synced via pane_update)
	if cfg.AutoTab {
		fileName := "clipboard-" + time.Now().Format("150405") + ext
		cm.node.createClipboardImagePane(imgData, ext, fileName)
	}
	// sync: send actual image content to peers (self-contained, no file fetch needed)
	if cfg.SyncEnabled {
		cm.node.broadcastClipboardContent(ClipboardPayload{
			ImageData: base64.StdEncoding.EncodeToString(imgData),
			ImageExt:  ext,
		})
	}
}

// WriteClipboard writes text received from a peer without triggering an echo.
func (cm *ClipboardMonitor) WriteClipboard(content string) {
	cm.mu.Lock()
	cm.lastWrittenText = content
	cm.lastText = content
	cm.lastFileHash = ""  // clipboard is now text from peer
	cm.lastImageHash = "" // clipboard is now text from peer
	cm.mu.Unlock()

	if err := cm.sys.WriteText(content); err != nil {
		log.Printf("[clipboard] write error: %v", err)
	} else {
		log.Printf("[clipboard] wrote %d bytes from peer", len(content))
	}
}

// WriteClipboardImageData writes raw image bytes to the system clipboard
// without triggering an echo.
func (cm *ClipboardMonitor) WriteClipboardImageData(imgData []byte, ext string) {
	hash := hashBytes(imgData)

	cm.mu.Lock()
	cm.lastWrittenImageHash = hash
	cm.lastImageHash = hash
	cm.lastText = ""     // image on clipboard now
	cm.lastFileHash = "" // clipboard is now image from peer
	cm.mu.Unlock()

	// Write to temp file, then to clipboard (OS tools require files).
	tmpFile := filepath.Join(os.TempDir(), "toss_sync_"+generateID()+ext)
	if err := os.WriteFile(tmpFile, imgData, 0600); err != nil {
		log.Printf("[clipboard] write temp image failed: %v", err)
		return
	}
	defer func() { _ = os.Remove(tmpFile) }()

	if err := cm.sys.WriteImage(tmpFile); err != nil {
		log.Printf("[clipboard] write image error: %v", err)
	} else {
		log.Printf("[clipboard] wrote image to clipboard from peer (%d bytes)", len(imgData))
	}
}

// handleFileCheck detects file copies on the clipboard.
// Returns true if files are present (even if unchanged), preventing image check.
func (cm *ClipboardMonitor) handleFileCheck(currentText string) bool {
	paths, err := cm.sys.ReadFiles()
	if err != nil || len(paths) == 0 {
		return false
	}

	fileHash := hashFilePaths(paths)

	cm.mu.Lock()
	if fileHash == cm.lastFileHash || fileHash == cm.lastWrittenFileHash {
		cm.lastText = currentText
		cm.mu.Unlock()
		return true // files present but unchanged
	}
	cm.lastFileHash = fileHash
	cm.lastText = currentText
	cm.lastImageHash = "" // clipboard is now files, not image
	cm.mu.Unlock()

	// Filter: only regular files within size limits
	validPaths := cm.filterValidFiles(paths)
	if len(validPaths) == 0 {
		return true
	}

	log.Printf("[clipboard] detected %d file(s)", len(validPaths))

	cfg := cm.node.store.GetClipboardConfig()

	// Store and forward files once (shared by autoTab and sync)
	files := cm.node.storeAndForwardFiles(validPaths)
	if len(files) == 0 {
		return true
	}

	if cfg.AutoTab {
		cm.node.createClipboardFilePaneFromRefs(files)
	}
	if cfg.SyncEnabled {
		cm.node.broadcastClipboardContent(ClipboardPayload{Files: files})
	}
	return true
}

// filterValidFiles removes directories, too-large files, and enforces the max count.
func (cm *ClipboardMonitor) filterValidFiles(paths []string) []string {
	var valid []string
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			log.Printf("[clipboard] skipping %s: %v", filepath.Base(p), err)
			continue
		}
		if info.IsDir() {
			log.Printf("[clipboard] skipping directory: %s", filepath.Base(p))
			continue
		}
		if info.Size() > clipboardMaxFileSize {
			log.Printf("[clipboard] skipping %s: too large (%d bytes)", filepath.Base(p), info.Size())
			continue
		}
		valid = append(valid, p)
	}
	if len(valid) > clipboardMaxFileCount {
		log.Printf("[clipboard] too many files (%d), limiting to %d", len(valid), clipboardMaxFileCount)
		valid = valid[:clipboardMaxFileCount]
	}
	return valid
}

// WriteClipboardFiles writes file paths received from a peer without triggering an echo.
func (cm *ClipboardMonitor) WriteClipboardFiles(paths []string) {
	hash := hashFilePaths(paths)

	cm.mu.Lock()
	cm.lastWrittenFileHash = hash
	cm.lastFileHash = hash
	cm.lastText = ""      // files on clipboard now
	cm.lastImageHash = "" // clipboard is now files from peer
	cm.mu.Unlock()

	if err := cm.sys.WriteFiles(paths); err != nil {
		log.Printf("[clipboard] write files error: %v", err)
	} else {
		log.Printf("[clipboard] wrote %d file(s) to clipboard from peer", len(paths))
	}
}

// clipboardPaneName derives a short pane name from clipboard text.
func clipboardPaneName(content string) string {
	first := strings.SplitN(strings.TrimSpace(content), "\n", 2)[0]
	first = strings.TrimSpace(first)
	if len([]rune(first)) > 40 {
		first = string([]rune(first)[:40]) + "…"
	}
	if first == "" {
		return fmt.Sprintf("📋 Clipboard %s", time.Now().Format("15:04:05"))
	}
	return "📋 " + first
}
