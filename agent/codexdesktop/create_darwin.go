//go:build darwin && cgo

package codexdesktop

/*
#cgo LDFLAGS: -framework AppKit -framework ApplicationServices
#include <stdlib.h>
#include <stdint.h>
uintptr_t brodgePrepareDraft(const char *, char **);
int brodgeSubmitDraft(uintptr_t, char **);
void brodgeCloseDraft(uintptr_t);
int brodgeAccessibilityGranted(void);
void brodgeRequestAccessibility(void);
char *brodgeInspectComposer(char **);
*/
import "C"

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"unsafe"
)

type nativeDraft struct{ handle C.uintptr_t }

func desktopAccessibilityGranted() bool { return C.brodgeAccessibilityGranted() != 0 }

func inspectDesktopComposer(ctx context.Context) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var message *C.char
	report := C.brodgeInspectComposer(&message)
	if report != nil {
		defer C.free(unsafe.Pointer(report))
	}
	if message != nil {
		defer C.free(unsafe.Pointer(message))
		return nil, fmt.Errorf("%s", C.GoString(message))
	}
	if report == nil {
		return nil, fmt.Errorf("desktop-composer-report-unavailable")
	}
	var result any
	if err := json.Unmarshal([]byte(C.GoString(report)), &result); err != nil {
		return nil, err
	}
	return result, ctx.Err()
}

// prepareDesktopDraft opens Desktop's new-chat page with the text in its
// composer and waits until that exact draft is visible. Opening the link
// brings Desktop to the front; nothing is sent.
func prepareDesktopDraft(ctx context.Context, text string) (desktopDraft, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := desktopStateRoot()
	if err != nil {
		return nil, err
	}
	if err := checkCreationKeymap(filepath.Join(root, "keybindings.json")); err != nil {
		return nil, err
	}
	if !desktopAccessibilityGranted() {
		C.brodgeRequestAccessibility()
		return nil, fmt.Errorf("请在 macOS 系统设置 → 隐私与安全性 → 辅助功能中允许 Brodge，然后在 Web 重试创建")
	}
	link := "codex://new?" + url.Values{"prompt": {text}}.Encode()
	if err := exec.CommandContext(ctx, "/usr/bin/open", "-b", "com.openai.codex", link).Run(); err != nil {
		return nil, fmt.Errorf("desktop-new-chat-link-failed: %w", err)
	}
	prompt := C.CString(text)
	defer C.free(unsafe.Pointer(prompt))
	var message *C.char
	h := C.brodgePrepareDraft(prompt, &message)
	if message != nil {
		defer C.free(unsafe.Pointer(message))
		return nil, fmt.Errorf("%s", C.GoString(message))
	}
	if h == 0 {
		return nil, fmt.Errorf("desktop-creation-unavailable")
	}
	return &nativeDraft{h}, nil
}

func (d *nativeDraft) Submit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %v", errDraftNotSent, err)
	}
	var message *C.char
	status := C.brodgeSubmitDraft(d.handle, &message)
	text := "desktop-send-outcome-unknown"
	if message != nil {
		text = C.GoString(message)
		C.free(unsafe.Pointer(message))
	}
	switch status {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("%w: %s", errDraftNotSent, text)
	default:
		return fmt.Errorf("%s", text)
	}
}
func (d *nativeDraft) Close() { C.brodgeCloseDraft(d.handle); d.handle = 0 }
