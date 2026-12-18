//go:build ignore

// AST-level read-only security gate for internal/platform/observe and internal/privacy.
// Verifies per-GOOS/GOARCH build files contain ZERO OS write/focus injection APIs,
// resolves constant string concatenations/constants, and enforces a strict positive allowlist
// on every dynamic native FFI symbol lookup (NewProc, RegisterLibFunc, Dlsym, RegisterName, Dlopen).
package main

import (
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var forbiddenSymbols = map[string]struct{}{
	"SendInput":                    {},
	"CGEventPost":                  {},
	"CGEventPostToPid":             {},
	"CGWarpMouseCursorPosition":    {},
	"CGEventTapCreate":             {},
	"SetForegroundWindow":          {},
	"SetFocus":                     {},
	"SetCursorPos":                 {},
	"keybd_event":                  {},
	"mouse_event":                  {},
	"BringWindowToTop":             {},
	"SwitchToThisWindow":           {},
	"AttachThreadInput":            {},
	"PostMessageW":                 {},
	"PostMessageA":                 {},
	"SendMessageW":                 {},
	"SendMessageA":                 {},
	"SetWindowsHookExW":            {},
	"SetWindowsHookExA":            {},
	"AXUIElementPerformAction":     {},
	"AXUIElementSetAttributeValue": {},
	// Linux Wayland input injection and niri focus (broker-only internal/executor).
	"zwlr_virtual_pointer_manager_v1": {},
	"zwlr_virtual_pointer_v1":         {},
	"zwp_virtual_keyboard_manager_v1": {},
	"zwp_virtual_keyboard_v1":         {},
	"FocusWindow":                     {},
	"EVIOCGRAB":                       {},
}

// Strict positive allowlist for dynamic native libraries/procs/symbols/selectors in read-only observe packages.
var allowedNativeSymbols = map[string]struct{}{
	// macOS Frameworks
	"/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics":               {},
	"/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation":           {},
	"/System/Library/Frameworks/Foundation.framework/Foundation":                   {},
	"/System/Library/Frameworks/Carbon.framework/Carbon":                           {},
	"/System/Library/Frameworks/ScreenCaptureKit.framework/ScreenCaptureKit":       {},
	"/System/Library/Frameworks/ApplicationServices.framework/ApplicationServices": {},
	// macOS read-only C symbols
	"CGGetActiveDisplayList":                 {},
	"CGMainDisplayID":                        {},
	"CGDisplayBounds":                        {},
	"CGDisplayCopyDisplayMode":               {},
	"CGDisplayModeGetPixelWidth":             {},
	"CGDisplayModeGetPixelHeight":            {},
	"CGDisplayModeRelease":                   {},
	"CGDisplayRotation":                      {},
	"CGWindowListCopyWindowInfo":             {},
	"CGRectMakeWithDictionaryRepresentation": {},
	"CGImageGetWidth":                        {},
	"CGImageGetHeight":                       {},
	"CGImageRetain":                          {},
	"CGImageRelease":                         {},
	"CGColorSpaceCreateDeviceRGB":            {},
	"CGColorSpaceRelease":                    {},
	"CGBitmapContextCreate":                  {},
	"CGContextDrawImage":                     {},
	"CGContextRelease":                       {},
	"CFRelease":                              {},
	"CFRetain":                               {},
	"CFArrayGetCount":                        {},
	"CFArrayGetValueAtIndex":                 {},
	"CFDictionaryGetValue":                   {},
	"CFStringCreateWithCString":              {},
	"CFStringGetCString":                     {},
	"CFNumberGetValue":                       {},
	"IsSecureEventInputEnabled":              {},
	"AXIsProcessTrusted":                     {},
	"AXUIElementCreateApplication":           {},
	"AXUIElementCopyAttributeValue":          {},
	"AXUIElementCopyElementAtPosition":       {},
	"AXUIElementSetMessagingTimeout":         {},
	"AXValueGetValue":                        {},
	"kCGWindowNumber":                        {},
	"kCGWindowOwnerPID":                      {},
	"kCGWindowLayer":                         {},
	"kCGWindowOwnerName":                     {},
	"kCGWindowName":                          {},
	"kCGWindowBounds":                        {},
	// macOS read-only ObjC selectors
	"alloc":             {},
	"init":              {},
	"drain":             {},
	"retain":            {},
	"release":           {},
	"count":             {},
	"objectAtIndex:":    {},
	"addObject:":        {},
	"windows":           {},
	"displays":          {},
	"displayID":         {},
	"windowID":          {},
	"owningApplication": {},
	"processID":         {},
	"getShareableContentExcludingDesktopWindows:onScreenWindowsOnly:completionHandler:": {},
	"initWithDisplay:excludingWindows:":                                                 {},
	"setWidth:":                                                                         {},
	"setHeight:":                                                                        {},
	"setPixelFormat:":                                                                   {},
	"setShowsCursor:":                                                                   {},
	"captureImageWithFilter:configuration:completionHandler:": {},
	"localizedDescription": {},
	"UTF8String":           {},
	// Windows DLLs
	"user32.dll":   {},
	"gdi32.dll":    {},
	"shcore.dll":   {},
	"kernel32.dll": {},
	"dxgi.dll":     {},
	"d3d11.dll":    {},
	"dwmapi.dll":   {},
	// Windows read-only Win32 / DXGI / D3D11 / DWM procs
	"DwmGetWindowAttribute":         {},
	"GetDisplayConfigBufferSizes":   {},
	"QueryDisplayConfig":            {},
	"DisplayConfigGetDeviceInfo":    {},
	"GetCursorPos":                  {},
	"EnumChildWindows":              {},
	"GetParent":                     {},
	"GetClassNameW":                 {},
	"GetWindowLongW":                {},
	"IsWindowEnabled":               {},
	"CreateDXGIFactory1":            {},
	"D3D11CreateDevice":             {},
	"EnumDisplayMonitors":           {},
	"GetMonitorInfoW":               {},
	"MonitorFromWindow":             {},
	"EnumDisplaySettingsW":          {},
	"GetForegroundWindow":           {},
	"GetWindowThreadProcessId":      {},
	"GetWindowTextW":                {},
	"GetWindowRect":                 {},
	"GetWindowDisplayAffinity":      {},
	"GetLastActivePopup":            {},
	"IsWindowVisible":               {},
	"EnumWindows":                   {},
	"OpenInputDesktop":              {},
	"CloseDesktop":                  {},
	"GetUserObjectInformationW":     {},
	"GetDC":                         {},
	"ReleaseDC":                     {},
	"SetProcessDpiAwarenessContext": {},
	"GetDpiForMonitor":              {},
	"CreateCompatibleDC":            {},
	"DeleteDC":                      {},
	"CreateCompatibleBitmap":        {},
	"SelectObject":                  {},
	"DeleteObject":                  {},
	"BitBlt":                        {},
	"GetDIBits":                     {},
	"GetProcessTimes":               {},
}

// FFI lookup call names and the argument index holding the native symbol/library string.
var ffiLookupArgIdx = map[string]int{
	"NewLazySystemDLL":    0,
	"NewLazyDLL":          0,
	"NewProc":             0,
	"Dlopen":              0,
	"Dlsym":               1,
	"RegisterLibFunc":     2,
	"registerLibFuncSafe": 2,
	"RegisterName":        0,
}

func main() {
	goos := flag.String("goos", "", "Target GOOS")
	goarch := flag.String("goarch", "", "Target GOARCH")
	mode := flag.String("mode", "readonly-ffi", "Check mode: readonly-ffi, pure-core, mygo-ui-allowlist, or uiclient-readonly")
	selfTest := flag.Bool("self-test", false, "Run built-in negative self-tests for the AST checker")
	flag.Parse()

	if *selfTest {
		if err := runSelfTests(); err != nil {
			fmt.Fprintf(os.Stderr, "FAIL [Gate2b-SelfTest]: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if *mode != "readonly-ffi" && *mode != "pure-core" && *mode != "mygo-ui-allowlist" && *mode != "uiclient-readonly" {
		fmt.Fprintf(os.Stderr, "FAIL [Gate2b-AST]: unsupported mode %q\n", *mode)
		os.Exit(1)
	}

	dirs := flag.Args()
	if len(dirs) == 0 {
		fmt.Fprintln(os.Stderr, "FAIL [Gate2b-AST]: no target directories provided")
		os.Exit(1)
	}

	bctx := build.Default
	bctx.CgoEnabled = false
	if *goos != "" {
		bctx.GOOS = *goos
	}
	if *goarch != "" {
		bctx.GOARCH = *goarch
	}

	var violations []string
	totalFiles := 0

	for _, dir := range dirs {
		fi, err := os.Stat(dir)
		if err != nil || !fi.IsDir() {
			fmt.Fprintf(os.Stderr, "FAIL [Gate2b-AST]: directory %q missing or unreadable\n", dir)
			os.Exit(1)
		}
		pkg, err := bctx.ImportDir(dir, 0)
		if err != nil {
			fmt.Fprintf(os.Stderr, "FAIL [Gate2b-AST]: import %s (%s/%s): %v\n", dir, bctx.GOOS, bctx.GOARCH, err)
			os.Exit(1)
		}
		if len(pkg.GoFiles) == 0 {
			fmt.Fprintf(os.Stderr, "FAIL [Gate2b-AST]: no Go files matched in %s for %s/%s\n", dir, bctx.GOOS, bctx.GOARCH)
			os.Exit(1)
		}
		fset := token.NewFileSet()
		parsed := make([]*ast.File, 0, len(pkg.GoFiles))
		consts := make(map[string]string)

		for _, name := range pkg.GoFiles {
			path := filepath.Join(dir, name)
			f, err := parser.ParseFile(fset, path, nil, 0) // Comments excluded from AST walk -> zero comment false positives.
			if err != nil {
				fmt.Fprintf(os.Stderr, "FAIL [Gate2b-AST]: parse %s: %v\n", path, err)
				os.Exit(1)
			}
			parsed = append(parsed, f)
			collectStringConsts(f, consts)
			totalFiles++
		}
		for _, f := range parsed {
			switch *mode {
			case "pure-core":
				violations = append(violations, inspectPureCoreFile(fset, f, consts)...)
			case "mygo-ui-allowlist":
				violations = append(violations, inspectMyGoUIAllowlistFile(fset, f, consts)...)
			case "uiclient-readonly":
				violations = append(violations, inspectUIClientReadOnlyFile(fset, f, consts)...)
			default:
				violations = append(violations, inspectFile(fset, f, consts)...)
			}
		}
	}

	if totalFiles == 0 {
		fmt.Fprintln(os.Stderr, "FAIL [Gate2b-AST]: zero Go files scanned")
		os.Exit(1)
	}
	if len(violations) > 0 {
		for _, v := range violations {
			fmt.Fprintln(os.Stderr, "FAIL [Gate2b-AST]:", v)
		}
		os.Exit(1)
	}
}

func collectStringConsts(f *ast.File, out map[string]string) {
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if i < len(vs.Values) {
					if val, ok := evalStringExpr(vs.Values[i], out); ok {
						out[name.Name] = val
					}
				}
			}
		}
	}
}

func evalStringExpr(expr ast.Expr, consts map[string]string) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			s, err := strconv.Unquote(e.Value)
			if err == nil {
				return s, true
			}
		}
	case *ast.Ident:
		if v, ok := consts[e.Name]; ok {
			return v, true
		}
	case *ast.ParenExpr:
		return evalStringExpr(e.X, consts)
	case *ast.BinaryExpr:
		if e.Op == token.ADD {
			l, okL := evalStringExpr(e.X, consts)
			r, okR := evalStringExpr(e.Y, consts)
			if okL && okR {
				return l + r, true
			}
		}
	}
	return "", false
}

func callName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

func inspectFile(fset *token.FileSet, f *ast.File, consts map[string]string) []string {
	var errs []string
	// Allow only the two internal wrapper definitions (registerLibFuncSafe, loadCFStringSymbol)
	// to forward their parameter to purego.Dlsym, while strictly checking every callsite (including init)
	// and forbidding any non-call alias/value reference to either helper or raw FFI lookup functions.
	var inHelperFunc string

	localHelpers := map[string]int{
		"registerLibFuncSafe": 2,
		"loadCFStringSymbol":  1,
	}

	// Track direct call-target nodes and helper definition names so aliasing an FFI lookup
	// function or local helper (e.g. f := mod.NewProc or f := registerLibFuncSafe) is rejected.
	directCallFuns := make(map[ast.Node]struct{})
	directCallIdents := make(map[*ast.Ident]struct{})
	declFuncIdents := make(map[*ast.Ident]struct{})
	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			directCallFuns[node.Fun] = struct{}{}
			switch fn := node.Fun.(type) {
			case *ast.Ident:
				directCallIdents[fn] = struct{}{}
			case *ast.SelectorExpr:
				directCallIdents[fn.Sel] = struct{}{}
			}
		case *ast.FuncDecl:
			declFuncIdents[node.Name] = struct{}{}
		}
		return true
	})

	validateAllowlistedSym := func(pos token.Pos, fnName string, expr ast.Expr) {
		sym, ok := evalStringExpr(expr, consts)
		if !ok {
			errs = append(errs, fmt.Sprintf("%s: dynamic/non-constant FFI symbol passed to %s (rejected fail-closed)", fset.Position(pos), fnName))
			return
		}
		if _, bad := forbiddenSymbols[sym]; bad {
			errs = append(errs, fmt.Sprintf("%s: forbidden FFI symbol %q in %s", fset.Position(pos), sym, fnName))
			return
		}
		if _, allowed := allowedNativeSymbols[sym]; !allowed {
			errs = append(errs, fmt.Sprintf("%s: FFI symbol %q in %s is not in read-only allowlist", fset.Position(pos), sym, fnName))
		}
	}

	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncDecl:
			inHelperFunc = node.Name.Name
			return true

		case *ast.SelectorExpr:
			if _, tracked := ffiLookupArgIdx[node.Sel.Name]; tracked {
				if _, isDirectCall := directCallFuns[node]; !isDirectCall {
					pos := fset.Position(node.Pos())
					errs = append(errs, fmt.Sprintf("%s: non-call reference/alias to FFI lookup %q is forbidden", pos, node.Sel.Name))
				}
			}
			if _, tracked := localHelpers[node.Sel.Name]; tracked {
				if _, isDirectCall := directCallFuns[node]; !isDirectCall {
					pos := fset.Position(node.Pos())
					errs = append(errs, fmt.Sprintf("%s: non-call reference/alias to local FFI helper %q is forbidden", pos, node.Sel.Name))
				}
			}

		case *ast.Ident:
			if _, bad := forbiddenSymbols[node.Name]; bad {
				pos := fset.Position(node.Pos())
				errs = append(errs, fmt.Sprintf("%s: forbidden identifier %q", pos, node.Name))
			}
			if _, isHelper := localHelpers[node.Name]; isHelper {
				_, isCall := directCallIdents[node]
				_, isDecl := declFuncIdents[node]
				if !isCall && !isDecl {
					pos := fset.Position(node.Pos())
					errs = append(errs, fmt.Sprintf("%s: non-call reference/alias to local FFI helper %q is forbidden", pos, node.Name))
				}
			}
			if _, isLookup := ffiLookupArgIdx[node.Name]; isLookup {
				_, isCall := directCallIdents[node]
				_, isDecl := declFuncIdents[node]
				if !isCall && !isDecl {
					pos := fset.Position(node.Pos())
					errs = append(errs, fmt.Sprintf("%s: non-call reference/alias to FFI lookup %q is forbidden", pos, node.Name))
				}
			}

		case *ast.BasicLit:
			if node.Kind == token.STRING {
				if val, err := strconv.Unquote(node.Value); err == nil {
					if _, bad := forbiddenSymbols[val]; bad {
						pos := fset.Position(node.Pos())
						errs = append(errs, fmt.Sprintf("%s: forbidden string literal %q", pos, val))
					}
				}
			}

		case *ast.BinaryExpr:
			if val, ok := evalStringExpr(node, consts); ok {
				if _, bad := forbiddenSymbols[val]; bad {
					pos := fset.Position(node.Pos())
					errs = append(errs, fmt.Sprintf("%s: forbidden folded string %q", pos, val))
				}
			}

		case *ast.CallExpr:
			name := callName(node.Fun)
			if argIdx, isHelper := localHelpers[name]; isHelper {
				if argIdx >= len(node.Args) {
					errs = append(errs, fmt.Sprintf("%s: malformed call to %s missing symbol argument", fset.Position(node.Pos()), name))
					return true
				}
				validateAllowlistedSym(node.Pos(), name, node.Args[argIdx])
				return true
			}
			if argIdx, tracked := ffiLookupArgIdx[name]; tracked {
				if inHelperFunc == "registerLibFuncSafe" || inHelperFunc == "loadCFStringSymbol" {
					return true
				}
				if argIdx >= len(node.Args) {
					return true
				}
				validateAllowlistedSym(node.Pos(), name, node.Args[argIdx])
			}
		}
		return true
	})

	return errs
}

func isForbiddenPureCoreImport(path string) bool {
	switch path {
	case "os/exec", "unsafe", "syscall", "github.com/ebitengine/purego", "github.com/ebitengine/purego/objc":
		return true
	}
	return strings.HasPrefix(path, "golang.org/x/sys/") || path == "golang.org/x/sys" ||
		strings.HasPrefix(path, "github.com/ebitengine/purego/")
}

func inspectPureCoreFile(fset *token.FileSet, f *ast.File, consts map[string]string) []string {
	var errs []string
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if isForbiddenPureCoreImport(path) {
			pos := fset.Position(imp.Pos())
			errs = append(errs, fmt.Sprintf("%s: pure-core package forbids native/exec import %q", pos, path))
		}
	}
	// Also forbid any write/injection symbol identifiers or string literals.
	errs = append(errs, inspectFile(fset, f, consts)...)
	return errs
}

// Gate 2d: Strict positive capability allowlist for internal/ui and internal/adapters/mygo (Pi P1-6).
// plugins/glass is strictly a pure visual GPU shader material (Metal/HLSL/GLSL/CPU blur & refraction)
// importing only fmt/math/time/mygo/style/mygo/ui with zero OS privilege or FFI surface.
var allowedMyGoImports = map[string]struct{}{
	"github.com/egoist/mygo":                        {},
	"github.com/egoist/mygo/ui":                     {},
	"github.com/egoist/mygo/style":                  {},
	"github.com/egoist/mygo/audio":                  {},
	"github.com/egoist/mygo/plugins/audiocapture":   {},
	"github.com/egoist/mygo/plugins/glass":          {},
	"github.com/egoist/mygo/plugins/permissionflow": {},
}

var forbiddenMyGoCapabilities = map[string]struct{}{
	// Disallowed MyGo desktop modules in M1 read-only mode
	"Shell":     {},
	"Clipboard": {},
	"WebView":   {},
	// Disallowed audiocapture loopback source (ADR-0002 forbids SystemAudio in M1)
	"KindSystem": {},
	// Disallowed OS permissions in M1 (deferred to M1.5 with explicit re-consent)
	"Accessibility":   {},
	"InputMonitoring": {},
	"AppleEvents":     {},
	"Automation":      {},
	"Camera":          {},
	"Location":        {},
}

func inspectMyGoUIAllowlistFile(fset *token.FileSet, f *ast.File, consts map[string]string) []string {
	var errs []string
	mygoAliases := make(map[string]string) // local package identifier -> import path

	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if isForbiddenPureCoreImport(path) {
			pos := fset.Position(imp.Pos())
			errs = append(errs, fmt.Sprintf("%s: Gate2d forbids native/exec import %q in UI/MyGo layer", pos, path))
			continue
		}
		if path == "github.com/egoist/mygo" || strings.HasPrefix(path, "github.com/egoist/mygo/") {
			if _, ok := allowedMyGoImports[path]; !ok {
				pos := fset.Position(imp.Pos())
				errs = append(errs, fmt.Sprintf("%s: Gate2d unallowlisted MyGo subpackage %q (update ADR-0002 + Gate 2d allowlist if justified)", pos, path))
				continue
			}
			// Reject dot-imports fail-closed so forbidden capabilities (Shell/Clipboard/Accessibility/KindSystem)
			// can never bypass SelectorExpr checks as bare identifiers (Pi P1-6).
			if imp.Name != nil && imp.Name.Name == "." {
				pos := fset.Position(imp.Pos())
				errs = append(errs, fmt.Sprintf("%s: Gate2d forbids dot-import of MyGo package %q", pos, path))
				continue
			}
			alias := filepath.Base(path)
			if imp.Name != nil && imp.Name.Name != "_" {
				alias = imp.Name.Name
			}
			mygoAliases[alias] = path
		}
	}

	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			if xIdent, ok := node.X.(*ast.Ident); ok {
				if _, isMyGo := mygoAliases[xIdent.Name]; isMyGo {
					if _, bad := forbiddenMyGoCapabilities[node.Sel.Name]; bad {
						pos := fset.Position(node.Pos())
						errs = append(errs, fmt.Sprintf("%s: Gate2d forbids MyGo capability %s.%s in M1 read-only mode", pos, xIdent.Name, node.Sel.Name))
					}
				}
			}
		case *ast.AssignStmt:
			// Forbid imperative assignment to .SystemAudio (e.g. opts.SystemAudio = true or variable; Pi P1-6).
			for _, lhs := range node.Lhs {
				if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "SystemAudio" {
					pos := fset.Position(sel.Pos())
					errs = append(errs, fmt.Sprintf("%s: Gate2d forbids assigning SystemAudio field imperatively in M1", pos))
				}
			}
		case *ast.CompositeLit:
			// Forbid positional (unkeyed) audiocapture.Options literals that could smuggle SystemAudio=true (Pi P1-6).
			if sel, ok := node.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Options" {
				if xIdent, ok := sel.X.(*ast.Ident); ok && mygoAliases[xIdent.Name] == "github.com/egoist/mygo/plugins/audiocapture" {
					for _, elt := range node.Elts {
						if _, keyed := elt.(*ast.KeyValueExpr); !keyed {
							pos := fset.Position(elt.Pos())
							errs = append(errs, fmt.Sprintf("%s: Gate2d requires keyed fields on audiocapture.Options (positional literal rejected)", pos))
						}
					}
				}
			}
		case *ast.KeyValueExpr:
			if kIdent, ok := node.Key.(*ast.Ident); ok && kIdent.Name == "SystemAudio" {
				if vIdent, ok := node.Value.(*ast.Ident); !ok || vIdent.Name != "false" {
					pos := fset.Position(node.Pos())
					errs = append(errs, fmt.Sprintf("%s: Gate2d requires SystemAudio: false in M1 (got non-false value)", pos))
				}
			}
		}
		return true
	})

	errs = append(errs, inspectFile(fset, f, consts)...)
	return errs
}

// ADR-0004 (Codex P2-13): TRUE positive allowlist for internal/uiclient IPC message constants,
// literal wire message types, and .Call(...) second arguments. Any new or unknown IPC message
// type, dynamic message variable, or raw filesystem deletion/write call is rejected fail-closed!
var allowedUIClientIPCMsgConsts = map[string]struct{}{
	"MsgUserIntent":    {},
	"MsgBrokerStatus":  {},
	"MsgTaskList":      {},
	"MsgTaskSteps":     {},
	"MsgVFSRead":       {},
	"MsgEmergencyStop": {},
	"MsgDataClear":     {},
}

var allowedUIClientIPCMsgWire = map[string]struct{}{
	"user.intent":    {},
	"broker.status":  {},
	"task.list":      {},
	"task.steps":     {},
	"vfs.read":       {},
	"emergency.stop": {},
	"data.clear":     {},
}

var forbiddenUIClientFSFuncs = map[string]struct{}{
	"Remove":    {},
	"RemoveAll": {},
	"WriteFile": {},
	"Create":    {},
	"OpenFile":  {},
	"Rename":    {},
	"Link":      {},
}

func inspectUIClientReadOnlyFile(fset *token.FileSet, f *ast.File, consts map[string]string) []string {
	var errs []string
	ipcAliases := make(map[string]struct{})
	osAliases := make(map[string]struct{})
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if isForbiddenPureCoreImport(path) {
			errs = append(errs, fmt.Sprintf("%s: uiclient forbids native/exec import %q", fset.Position(imp.Pos()), path))
		}
		if path == "github.com/egoist/mygo" || strings.HasPrefix(path, "github.com/egoist/mygo/") {
			errs = append(errs, fmt.Sprintf("%s: uiclient must remain zero-MyGo (forbids %q)", fset.Position(imp.Pos()), path))
		}
		if path == "os" {
			alias := "os"
			if imp.Name != nil && imp.Name.Name != "_" {
				alias = imp.Name.Name
			}
			osAliases[alias] = struct{}{}
		}
		if strings.HasPrefix(path, "github.com/web-casa/divemakeup/internal/") {
			switch path {
			case "github.com/web-casa/divemakeup/internal/domain",
				"github.com/web-casa/divemakeup/internal/dsl",
				"github.com/web-casa/divemakeup/internal/ipc":
				if path == "github.com/web-casa/divemakeup/internal/ipc" {
					if imp.Name != nil && imp.Name.Name == "." {
						errs = append(errs, fmt.Sprintf("%s: uiclient forbids dot-import of internal/ipc", fset.Position(imp.Pos())))
					} else {
						alias := "ipc"
						if imp.Name != nil && imp.Name.Name != "_" {
							alias = imp.Name.Name
						}
						ipcAliases[alias] = struct{}{}
					}
				}
			default:
				errs = append(errs, fmt.Sprintf("%s: uiclient forbids internal import %q", fset.Position(imp.Pos()), path))
			}
		}
	}

	isAllowlistedIPCMessageExpr := func(expr ast.Expr) bool {
		if sel, ok := expr.(*ast.SelectorExpr); ok {
			if xIdent, ok := sel.X.(*ast.Ident); ok {
				if _, isIPC := ipcAliases[xIdent.Name]; isIPC {
					_, allowed := allowedUIClientIPCMsgConsts[sel.Sel.Name]
					return allowed
				}
			}
		}
		if val, ok := evalStringExpr(expr, consts); ok {
			_, allowed := allowedUIClientIPCMsgWire[val]
			return allowed
		}
		return false
	}

	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			if xIdent, ok := node.X.(*ast.Ident); ok {
				if _, isIPC := ipcAliases[xIdent.Name]; isIPC {
					// Positive allowlist for EVERY ipc.Msg* constant referenced in uiclient!
					if strings.HasPrefix(node.Sel.Name, "Msg") {
						if _, allowed := allowedUIClientIPCMsgConsts[node.Sel.Name]; !allowed {
							errs = append(errs, fmt.Sprintf("%s: uiclient forbids unallowlisted IPC message constant %s.%s (ADR-0004 positive allowlist)", fset.Position(node.Pos()), xIdent.Name, node.Sel.Name))
						}
					}
					// Forbid raw SubscribeApproval / Server / WriteTicket helpers in uiclient.
					switch node.Sel.Name {
					case "SubscribeApproval", "NewServer", "WriteTicketFile", "WriteTicketFileExclusive", "WriteTicketPointerExclusive", "NewAuthenticator":
						errs = append(errs, fmt.Sprintf("%s: uiclient forbids privileged IPC symbol %s.%s (ADR-0004)", fset.Position(node.Pos()), xIdent.Name, node.Sel.Name))
					}
				}
				if _, isOS := osAliases[xIdent.Name]; isOS {
					if _, bad := forbiddenUIClientFSFuncs[node.Sel.Name]; bad {
						errs = append(errs, fmt.Sprintf("%s: uiclient forbids filesystem mutation/deletion %s.%s (Codex P0-04)", fset.Position(node.Pos()), xIdent.Name, node.Sel.Name))
					}
				}
			}
		case *ast.CallExpr:
			// Positive allowlist on EVERY .Call(ctx, msgType, ...) invocation in uiclient:
			// msgType MUST statically resolve to one of the 6 allowlisted read-only/intent constants!
			if sel, ok := node.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Call" && len(node.Args) >= 2 {
				if !isAllowlistedIPCMessageExpr(node.Args[1]) {
					errs = append(errs, fmt.Sprintf("%s: uiclient .Call() msgType argument is not in positive read-only allowlist (dynamic/unallowlisted message rejected fail-closed)", fset.Position(node.Args[1].Pos())))
				}
			}
		}
		return true
	})
	errs = append(errs, inspectFile(fset, f, consts)...)
	return errs
}

func runSelfTests() error {
	cases := []struct {
		name        string
		mode        string
		src         string
		wantFailure bool
	}{
		{
			name:        "direct_SendInput",
			mode:        "readonly-ffi",
			src:         `package p; func f() { _ = mod.NewProc("SendInput") }`,
			wantFailure: true,
		},
		{
			name:        "wayland_virtual_pointer_bind",
			mode:        "readonly-ffi",
			src:         `package p; func f() { bind(1, "zwlr_virtual_pointer_" + "manager_v1", 2) }`,
			wantFailure: true,
		},
		{
			name:        "niri_focus_action",
			mode:        "readonly-ffi",
			src:         `package p; func f() { _ = map[string]any{"FocusWindow": 1} }`,
			wantFailure: true,
		},
		{
			name:        "concatenated_SendInput",
			mode:        "readonly-ffi",
			src:         `package p; func f() { _ = mod.NewProc("Send" + "Input") }`,
			wantFailure: true,
		},
		{
			name:        "const_folded_SetFocus",
			mode:        "readonly-ffi",
			src:         `package p; const a = "Set"; const b = "Focus"; func f() { _ = mod.NewProc(a + b) }`,
			wantFailure: true,
		},
		{
			name:        "dynamic_symbol_fail_closed",
			mode:        "readonly-ffi",
			src:         `package p; func f(name string) { _ = mod.NewProc(name) }`,
			wantFailure: true,
		},
		{
			name:        "ffi_lookup_alias_bypass_rejected",
			mode:        "readonly-ffi",
			src:         `package p; func f() { fn := mod.NewProc; _ = fn("GetWindowRect") }`,
			wantFailure: true,
		},
		{
			name:        "local_helper_alias_bypass_rejected",
			mode:        "readonly-ffi",
			src:         `package p; func registerLibFuncSafe(a any, b uintptr, c string) error { return nil }; func f() { fn := registerLibFuncSafe; _ = fn(nil, 0, "CGGetActiveDisplayList") }`,
			wantFailure: true,
		},
		{
			name:        "dynamic_registerLibFuncSafe_in_init_rejected",
			mode:        "readonly-ffi",
			src:         `package p; func (d *s) init(sym string) { _ = registerLibFuncSafe(nil, 0, sym) }`,
			wantFailure: true,
		},
		{
			name:        "unallowlisted_registerLibFuncSafe_in_init_rejected",
			mode:        "readonly-ffi",
			src:         `package p; func (d *s) init() { _ = registerLibFuncSafe(nil, 0, "UnknownSymbol") }`,
			wantFailure: true,
		},
		{
			name:        "unallowlisted_symbol_fail_closed",
			mode:        "readonly-ffi",
			src:         `package p; func f() { _ = mod.NewProc("UnknownProcW") }`,
			wantFailure: true,
		},
		{
			name:        "ax_write_perform_action_rejected",
			mode:        "readonly-ffi",
			src:         `package p; func f() { _ = registerLibFuncSafe(nil, 0, "AXUIElementPerformAction") }`,
			wantFailure: true,
		},
		{
			name:        "ax_write_set_attribute_rejected",
			mode:        "readonly-ffi",
			src:         `package p; func f() { _ = registerLibFuncSafe(nil, 0, "AXUIElementSetAttributeValue") }`,
			wantFailure: true,
		},
		{
			name:        "comment_mentioning_SendInput_allowed",
			mode:        "readonly-ffi",
			src:         `package p; // NEVER call SendInput here` + "\n" + `func f() { _ = mod.NewProc("GetWindowRect") }`,
			wantFailure: false,
		},
		{
			name:        "pure_core_forbids_os_exec",
			mode:        "pure-core",
			src:         `package p; import "os/exec"; func f() { _ = exec.Command("ls") }`,
			wantFailure: true,
		},
		{
			name:        "pure_core_forbids_unsafe",
			mode:        "pure-core",
			src:         `package p; import "unsafe"; func f(x int) uintptr { return unsafe.Sizeof(x) }`,
			wantFailure: true,
		},
		{
			name:        "pure_core_forbids_purego",
			mode:        "pure-core",
			src:         `package p; import "github.com/ebitengine/purego"; func f() { _ = purego.RTLD_LAZY }`,
			wantFailure: true,
		},
		{
			name:        "pure_core_forbids_xsys",
			mode:        "pure-core",
			src:         `package p; import "golang.org/x/sys/windows"; func f() { _ = windows.MAX_PATH }`,
			wantFailure: true,
		},
		{
			name:        "pure_core_allows_stdlib",
			mode:        "pure-core",
			src:         `package p; import "context"; func f(ctx context.Context) error { return ctx.Err() }`,
			wantFailure: false,
		},
		{
			name:        "gate2d_forbids_mygo_shell",
			mode:        "mygo-ui-allowlist",
			src:         `package p; import "github.com/egoist/mygo"; func f() { _ = mygo.Shell }`,
			wantFailure: true,
		},
		{
			name:        "gate2d_forbids_mygo_clipboard",
			mode:        "mygo-ui-allowlist",
			src:         `package p; import m "github.com/egoist/mygo"; func f() { _ = m.Clipboard }`,
			wantFailure: true,
		},
		{
			name:        "gate2d_forbids_permissionflow_accessibility",
			mode:        "mygo-ui-allowlist",
			src:         `package p; import "github.com/egoist/mygo/plugins/permissionflow"; func f() { _ = permissionflow.Accessibility }`,
			wantFailure: true,
		},
		{
			name:        "gate2d_forbids_audiocapture_system_audio_true",
			mode:        "mygo-ui-allowlist",
			src:         `package p; import "github.com/egoist/mygo/plugins/audiocapture"; func f() { _ = audiocapture.Options{SystemAudio: true} }`,
			wantFailure: true,
		},
		{
			name:        "gate2d_forbids_audiocapture_kind_system",
			mode:        "mygo-ui-allowlist",
			src:         `package p; import "github.com/egoist/mygo/plugins/audiocapture"; func f() { _ = audiocapture.KindSystem }`,
			wantFailure: true,
		},
		{
			name:        "gate2d_forbids_unallowlisted_mygo_plugin",
			mode:        "mygo-ui-allowlist",
			src:         `package p; import _ "github.com/egoist/mygo/plugins/automation"`,
			wantFailure: true,
		},
		{
			name:        "gate2d_forbids_os_exec_in_ui",
			mode:        "mygo-ui-allowlist",
			src:         `package p; import "os/exec"; func f() { _ = exec.Command("open") }`,
			wantFailure: true,
		},
		{
			name:        "gate2d_forbids_dot_import_mygo",
			mode:        "mygo-ui-allowlist",
			src:         `package p; import . "github.com/egoist/mygo"; func f() { _ = Shell }`,
			wantFailure: true,
		},
		{
			name:        "gate2d_forbids_assign_system_audio",
			mode:        "mygo-ui-allowlist",
			src:         `package p; import "github.com/egoist/mygo/plugins/audiocapture"; func f() { var o audiocapture.Options; o.SystemAudio = true }`,
			wantFailure: true,
		},
		{
			name:        "gate2d_forbids_positional_audiocapture_options",
			mode:        "mygo-ui-allowlist",
			src:         `package p; import "github.com/egoist/mygo/plugins/audiocapture"; func f() { _ = audiocapture.Options{"", true} }`,
			wantFailure: true,
		},
		{
			name:        "gate2d_allows_approved_mygo_readonly_surface",
			mode:        "mygo-ui-allowlist",
			src:         `package p; import ("github.com/egoist/mygo"; "github.com/egoist/mygo/plugins/audiocapture"; "github.com/egoist/mygo/plugins/permissionflow"); func f() { _ = mygo.Screen; _ = audiocapture.Options{SystemAudio: false}; _ = permissionflow.ScreenRecording }`,
			wantFailure: false,
		},
		{
			name:        "uiclient_forbids_action_proposal_const",
			mode:        "uiclient-readonly",
			src:         `package p; import "github.com/web-casa/divemakeup/internal/ipc"; func f() { _ = ipc.MsgActionProposal }`,
			wantFailure: true,
		},
		{
			name:        "uiclient_forbids_unknown_future_msg_const_positive_allowlist",
			mode:        "uiclient-readonly",
			src:         `package p; import "github.com/web-casa/divemakeup/internal/ipc"; func f() { _ = ipc.MsgBrandNewFutureWrite }`,
			wantFailure: true,
		},
		{
			name:        "uiclient_forbids_dynamic_call_msg_type",
			mode:        "uiclient-readonly",
			src:         `package p; import "github.com/web-casa/divemakeup/internal/ipc"; func f(c *ipc.Client, m string) { _ = c.Call(nil, m, nil, nil) }`,
			wantFailure: true,
		},
		{
			name:        "uiclient_forbids_vfs_patch_literal_in_call",
			mode:        "uiclient-readonly",
			src:         `package p; import "github.com/web-casa/divemakeup/internal/ipc"; func f(c *ipc.Client) { _ = c.Call(nil, "vfs."+"patch", nil, nil) }`,
			wantFailure: true,
		},
		{
			name:        "uiclient_forbids_os_remove",
			mode:        "uiclient-readonly",
			src:         `package p; import "os"; func f(p string) { _ = os.Remove(p) }`,
			wantFailure: true,
		},
		{
			name:        "uiclient_forbids_provision_peer",
			mode:        "uiclient-readonly",
			src:         `package p; import "github.com/web-casa/divemakeup/internal/ipc"; func f() { _ = ipc.MsgProvisionPeer }`,
			wantFailure: true,
		},
		{
			name:        "uiclient_allows_readonly_messages",
			mode:        "uiclient-readonly",
			src:         `package p; import "github.com/web-casa/divemakeup/internal/ipc"; func f(c *ipc.Client) { _ = c.Call(nil, ipc.MsgUserIntent, nil, nil); _ = c.Call(nil, ipc.MsgTaskList, nil, nil); _ = c.Call(nil, ipc.MsgTaskSteps, nil, nil); _ = c.Call(nil, ipc.MsgVFSRead, nil, nil); _ = c.Call(nil, ipc.MsgEmergencyStop, nil, nil); _ = c.Call(nil, ipc.MsgBrokerStatus, nil, nil); _ = c.Call(nil, ipc.MsgDataClear, nil, nil) }`,
			wantFailure: false,
		},
	}

	for _, tc := range cases {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, tc.name+".go", tc.src, 0)
		if err != nil {
			return fmt.Errorf("parse fixture %s: %w", tc.name, err)
		}
		consts := make(map[string]string)
		collectStringConsts(f, consts)
		var violations []string
		switch tc.mode {
		case "pure-core":
			violations = inspectPureCoreFile(fset, f, consts)
		case "mygo-ui-allowlist":
			violations = inspectMyGoUIAllowlistFile(fset, f, consts)
		case "uiclient-readonly":
			violations = inspectUIClientReadOnlyFile(fset, f, consts)
		default:
			violations = inspectFile(fset, f, consts)
		}
		failed := len(violations) > 0
		if failed != tc.wantFailure {
			return fmt.Errorf("fixture %s: got failed=%v (violations=%s), want %v",
				tc.name, failed, strings.Join(violations, "; "), tc.wantFailure)
		}
	}
	return nil
}
