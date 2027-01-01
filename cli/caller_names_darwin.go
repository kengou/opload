package main

import (
	"bytes"
	"encoding/xml"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

func wordSet(s string) map[string]bool {
	m := map[string]bool{}
	for f := range strings.FieldsSeq(s) {
		m[f] = true
	}
	return m
}

const (
	loginName         = "login"
	iTermServerPrefix = "iTermServer" // owns iTerm2's terminals and outlives it
	shellOptions      = "shell"       // key of valueOptions for every shell
	pythonName        = "python"
)

// The lists the classification relies on.
var (
	// knownAgents are coding agents that count as the actor for all they start;
	// the list only names actors, it never allows or refuses anything.
	knownAgents = wordSet("claude codex gemini cursor-agent aider opencode goose amp copilot")

	shellNames   = wordSet("sh bash zsh dash ksh fish tcsh csh nu pwsh")
	wrapperNames = wordSet("env nice nohup time xargs sudo doas su arch caffeinate timeout gtimeout setsid stdbuf gstdbuf genv gnice gnohup gtime gxargs")
	// sessionNames own a terminal (or are login) but are not app bundles. An
	// unlisted one is reported as a program, never as "you": the safe error.
	sessionNames = wordSet("login tmux screen zellij sshd sshd-session sshd-auth mosh-server wezterm-mux-server")
	// interpreterInline maps an interpreter to the option letters that mean
	// "inline code or a module follows".
	interpreterInline = map[string]string{
		pythonName: "cm", "node": "ep", "bun": "ep", "deno": "", "ruby": "e", "perl": "eE",
		"osascript": "e", "php": "rBRE", "lua": "e", "tclsh": "", "Rscript": "e",
	}
	// valueOptions take the next argument as their value, so that it is not
	// mistaken for the script.
	valueOptions = map[string]map[string]bool{
		pythonName:   wordSet("-W -X"),
		"node":       wordSet("-r --require --import --loader --experimental-loader -C --conditions --env-file"),
		"bun":        wordSet("-r --preload"),
		"ruby":       wordSet("-I -r -C"),
		"perl":       wordSet("-I"),
		shellOptions: wordSet("-o +o -O +O --rcfile --init-file"),
	}
	inlineLongOptions = []string{"--eval", "--print", "--command"}

	versionName = regexp.MustCompile(`^v?\d+(\.\d+)+`)
	pythonFile  = regexp.MustCompile(`^[Pp]ython[\d.]*$`)
	titleWord   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._+-]{0,31}$`)
)

// interpreterOf returns the key of interpreterInline for an executable name
// (python3.14, perl5.34), or "".
func interpreterOf(name string) string {
	if pythonFile.MatchString(name) {
		return pythonName
	}
	if _, ok := interpreterInline[name]; ok {
		return name
	}
	for _, in := range []string{"ruby", "perl", "lua", "php"} {
		if version, ok := strings.CutPrefix(name, in); ok && strings.Trim(version, "0123456789.") == "" {
			return in
		}
	}
	return ""
}

// exeName is the file name of an executable. Self-updating tools install as
// <tool>/versions/1.2.3: there the directory carries the name.
func exeName(path string) string {
	base := filepath.Base(path)
	if !versionName.MatchString(base) {
		return base
	}
	for dir := filepath.Dir(path); len(dir) > 1; dir = filepath.Dir(dir) {
		switch name := filepath.Base(dir); {
		case name == "versions", name == "bin", name == "bundles", name == "current", versionName.MatchString(name):
		default:
			return name
		}
	}
	return base
}

// appBundle returns the outermost bundle of an app's main or helper executable,
// or "". Command-line tools shipped inside an app
// (Xcode.app/.../usr/bin/make) are not in a Contents/MacOS directory.
func appBundle(path string) string {
	if !strings.HasSuffix(filepath.Dir(path), ".app/Contents/MacOS") {
		return ""
	}
	bundle, _, _ := strings.Cut(path, ".app/")
	return bundle + ".app"
}

// bundleInfo returns the string values of a bundle's Info.plist, first one per
// key. It is empty for a binary plist. The caller chooses the bundle, so the file
// is read like a profile, which cannot block or fill the memory.
func bundleInfo(bundle string) map[string]string {
	info := map[string]string{}
	data, err := readProfileFile(filepath.Join(bundle, "Contents", "Info.plist"))
	if err != nil {
		return info
	}
	d, key := xml.NewDecoder(bytes.NewReader(data)), ""
	for {
		token, err := d.Token()
		if err != nil {
			return info
		}
		el, ok := token.(xml.StartElement)
		if !ok || (el.Name.Local != "key" && el.Name.Local != "string") {
			continue
		}
		var text string
		if err := d.DecodeElement(&text, &el); err != nil {
			return info
		}
		if el.Name.Local == "key" {
			key = text
		} else if info[key] == "" {
			info[key] = text
		}
	}
}

// appName is the name the user knows an app by.
func appName(bundle string) string {
	info := bundleInfo(bundle)
	for _, key := range []string{"CFBundleDisplayName", "CFBundleName"} {
		if info[key] != "" {
			return info[key]
		}
	}
	return strings.TrimSuffix(filepath.Base(bundle), ".app")
}

// isMainExecutable reports whether path is the executable that opening the
// bundle starts, not a helper or a command-line tool beside it.
func isMainExecutable(bundle, path string) bool {
	main := bundleInfo(bundle)["CFBundleExecutable"]
	if main == "" {
		main = strings.TrimSuffix(filepath.Base(bundle), ".app")
	}
	return path == filepath.Join(bundle, "Contents", "MacOS", main)
}

// scriptOf returns the base name of the script a shell or interpreter runs, or
// "". Inline code and arguments cannot leak: it stops at the first sign of
// inline code and returns only the name of an existing regular file. title is
// the program name a process such as npm wrote over its arguments, or "".
func scriptOf(pid int, interpreter string) (script, title string) {
	_, argv := procArgs(pid)
	if len(argv) == 0 {
		return "", ""
	}
	inline := interpreterInline[interpreter]
	if interpreter == shellOptions {
		inline = "cs"
	}
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if arg == "" { // overwritten by a process title
			break
		}
		switch {
		case arg == "--":
			if i+1 < len(argv) {
				return scriptName(pid, argv[i+1]), ""
			}
			return "", ""
		case valueOptions[interpreter][arg]:
			i++
		case strings.HasPrefix(arg, "--"):
			if slices.ContainsFunc(inlineLongOptions, func(o string) bool { return strings.HasPrefix(arg, o) }) {
				return "", ""
			}
		case len(arg) > 1 && (arg[0] == '-' || arg[0] == '+'):
			if arg[0] == '-' && strings.ContainsAny(arg[1:], inline) {
				return "", ""
			}
		case arg == "run" && (interpreter == "bun" || interpreter == "deno"):
		default:
			return scriptName(pid, arg), ""
		}
	}
	if word, _, ok := strings.Cut(argv[0], " "); ok && titleWord.MatchString(word) {
		return "", word
	}
	return "", ""
}

func scriptName(pid int, path string) string {
	if path == "-" {
		return ""
	}
	if !filepath.IsAbs(path) {
		cwd := cwdOf(pid)
		if cwd == "" {
			return ""
		}
		path = filepath.Join(cwd, path)
	}
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return filepath.Base(path)
}
