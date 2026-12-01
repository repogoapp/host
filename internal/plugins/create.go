package plugins

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/filelock"
	"github.com/repogoapp/host/tunnelwire"
)

// The starter `repogo plugins new` writes: real files with __name__ and
// __title__ in place of the plugin's name and title, in file names too.
// `all:` keeps __name__.test.ts, which embed would skip for its underscore.
//
//go:embed all:template
var template embed.FS

// pluginName is the SDK's rule for a plugin's folder (runtime.ts pluginName).
var pluginName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// Created is what Create wrote, for the CLI to print.
type Created struct {
	Dir   string
	Files []string
	// Page is the page: link in plugin.ui; empty without a page.
	Page string
	// TabMade is true when plugin.ui was made for it.
	TabMade bool
	// SDKInstalled is whether @repogo/plugins/testing, which the starter's
	// test imports, is installed beside the plugins; the host runs plugins
	// with its own copy either way.
	SDKInstalled bool
}

// Create writes a plugin from the starter into dir, the plugins folder:
// app.ts, a test and, with page, pages/index.ui linked from plugin.ui's first
// Section. It refuses a name the SDK wouldn't load, an existing folder or a
// plugin.ui it can't add to, writing nothing. The plugin is staged in a
// hidden folder and moved in whole, so the host never loads half of one.
func Create(dir, name, title string, page bool) (Created, error) {
	if !pluginName.MatchString(name) {
		return Created{}, fmt.Errorf("a plugin's name is lowercase letters, digits and hyphens, starting with a letter: %q", name)
	}
	if tunnelwire.ReservedPluginName(name) {
		return Created{}, fmt.Errorf("%q is RepoGo's own; choose another name", name)
	}
	title = strings.TrimSpace(title)
	if title == "" {
		title = titleOf(name)
	}
	if strings.ContainsFunc(title, unicode.IsControl) || strings.Contains(title, "{{") {
		return Created{}, fmt.Errorf("a title is one line of plain text: %q", title)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Created{}, err
	}
	// One Create at a time: two read-modify-writes of plugin.ui would lose
	// one's entry.
	unlock, err := lockPlugins(dir)
	if err != nil {
		return Created{}, err
	}
	defer unlock()

	target := filepath.Join(dir, name)
	if _, err := os.Lstat(target); err == nil {
		return Created{}, fmt.Errorf("%s already exists", target)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Created{}, err
	}
	out := Created{Dir: target}
	// The test's import: an older install (0.1.32 here) has no testing entry.
	_, err = os.Stat(filepath.Join(dir, "node_modules", "@repogo", "plugins", "dist", "testing.js"))
	out.SDKInstalled = err == nil

	tab := filepath.Join(dir, "plugin.ui")
	var ui []byte
	if page {
		out.Page = "~/.repogo/plugins/" + name + "/pages/index.ui"
		if ui, out.TabMade, err = withTab(tab, name, title, out.Page); err != nil {
			return Created{}, err
		}
	}

	files, err := starter(name, title, page)
	if err != nil {
		return Created{}, err
	}
	// Hidden, so the host's loader (names start with a letter) skips it.
	staged, err := os.MkdirTemp(dir, ".new-"+name+"-")
	if err != nil {
		return Created{}, err
	}
	defer os.RemoveAll(staged)
	if err := os.Chmod(staged, 0o755); err != nil {
		return Created{}, err
	}
	for _, f := range files {
		p := filepath.Join(staged, filepath.FromSlash(f.path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return Created{}, err
		}
		if err := os.WriteFile(p, f.body, 0o644); err != nil {
			return Created{}, err
		}
		out.Files = append(out.Files, filepath.Join(target, filepath.FromSlash(f.path)))
	}
	// The tab first, then the plugin: a crash between them leaves a link to a
	// page not there yet, and running it again finishes the job, as the link
	// is found and kept. A failed move puts plugin.ui back.
	if ui != nil {
		before, readErr := os.ReadFile(tab)
		if err := writeTab(tab, ui); err != nil {
			return Created{}, err
		}
		if err := os.Rename(staged, target); err != nil {
			if readErr == nil {
				_ = writeTab(tab, before)
			} else {
				_ = os.Remove(tab)
			}
			return Created{}, err
		}
		return out, nil
	}
	if err := os.Rename(staged, target); err != nil {
		return Created{}, err
	}
	return out, nil
}

// Create writes a plugin from the starter into the environment's plugins folder.
func (s *Service) Create(name, title string, page bool) (Created, error) {
	if s.cfg.Global == "" {
		return Created{}, errors.New("this host has no plugins folder")
	}
	return Create(s.cfg.Global, name, title, page)
}

// lockPlugins holds dir's lock for Create until the returned func runs.
func lockPlugins(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, ".plugin.ui.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := filelock.Lock(f); err != nil {
		f.Close()
		return nil, err
	}
	return func() { filelock.Unlock(f); f.Close() }, nil
}

// writeTab replaces plugin.ui whole, through a temporary file and a rename,
// so a failed write never leaves the user's tab cut short. A symlinked
// plugin.ui has its target replaced and stays a link.
func writeTab(file string, ui []byte) error {
	real, err := tabFile(file)
	if err != nil {
		return err
	}
	return apphome.WriteFile(real, ui, 0o644)
}

// tabFile is the file plugin.ui is: itself, or a symlink's target. A
// symlink to nothing is refused rather than replaced with a file.
func tabFile(file string) (string, error) {
	info, err := os.Lstat(file)
	if err != nil || info.Mode()&fs.ModeSymlink == 0 {
		return file, nil
	}
	real, err := filepath.EvalSymlinks(file)
	if err != nil {
		target, _ := os.Readlink(file)
		return "", fmt.Errorf("%s links to %s, which isn't there; fix the link or pass --no-page", file, target)
	}
	return real, nil
}

type starterFile struct {
	path string
	body []byte
}

// starter is the template's files with the name and title filled in, each
// escaped for its file: a JavaScript string in .ts, an XML attribute in .ui.
func starter(name, title string, page bool) ([]starterFile, error) {
	quoted, err := json.Marshal(title)
	if err != nil {
		return nil, err
	}
	// Without its own quotes; a quote inside stays escaped.
	inTS := strings.NewReplacer("__name__", name, "__title__", string(quoted[1:len(quoted)-1]))
	inUI := strings.NewReplacer("__name__", name, "__title__", html.EscapeString(title))
	var files []starterFile
	err = fs.WalkDir(template, "template", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		rel := strings.TrimPrefix(p, "template/")
		if !page && strings.HasPrefix(rel, "pages/") {
			return nil
		}
		body, err := template.ReadFile(p)
		if err != nil {
			return err
		}
		fill := inTS
		if path.Ext(rel) == ".ui" {
			fill = inUI
		}
		files = append(files, starterFile{path: strings.ReplaceAll(rel, "__name__", name), body: []byte(fill.Replace(string(body)))})
		return nil
	})
	return files, err
}

// titleOf is a name as words: "app-store" is "App Store".
func titleOf(name string) string {
	words := strings.Split(name, "-")
	for i, w := range words {
		if w != "" {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

var (
	xmlComment   = regexp.MustCompile(`(?s)<!--.*?-->`)
	sectionStart = regexp.MustCompile(`<Section[\s/>]`)
)

// withTab is plugin.ui linking the page: an Item at the end of its first
// Section, indented as the Item before it, in the file's own line endings.
// A missing plugin.ui is made with one Section (made is true); nil means it
// already links the page. Comments are skipped: a </Section> or a link in
// one doesn't count.
func withTab(file, name, title, page string) (ui []byte, made bool, err error) {
	item := fmt.Sprintf(`<Item icon="puzzlepiece.extension.fill" iconColor="blue" label="%s" action="page:%s"/>`, html.EscapeString(title), page)
	if _, err := tabFile(file); err != nil {
		return nil, false, err
	}
	body, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return []byte("<List>\n  <Section label=\"Plugins\">\n    " + item + "\n  </Section>\n</List>\n"), true, nil
	}
	if err != nil {
		return nil, false, err
	}
	text := string(body)
	// Copies the same length as text, to search: without comments, and also
	// without attribute values, so a </Section> in a label isn't the tag.
	bare := xmlComment.ReplaceAllStringFunc(text, func(c string) string { return strings.Repeat(" ", len(c)) })
	if regexp.MustCompile(`\saction\s*=\s*"page:` + regexp.QuoteMeta(page) + `"`).MatchString(bare) {
		return nil, false, nil
	}
	markup := blankValues(bare)
	refuse := func(why string) ([]byte, bool, error) {
		return nil, false, fmt.Errorf("%s %s; add <Item label=%q action=\"page:%s\"/> to it yourself, or pass --no-page", file, why, title, page)
	}
	open := sectionStart.FindStringIndex(markup)
	if open == nil {
		return refuse("has no <Section> to add " + name + " to")
	}
	tagEnd := strings.Index(markup[open[0]:], ">")
	if tagEnd < 0 {
		return refuse("has a <Section> that never closes")
	}
	tagEnd += open[0]
	if markup[tagEnd-1] == '/' {
		return refuse("starts with an empty <Section/>")
	}
	end := strings.Index(markup[tagEnd:], "</Section>")
	if end < 0 {
		return refuse("has a <Section> with no </Section>")
	}
	end += tagEnd

	newline := "\n"
	if strings.Contains(text, "\r\n") {
		newline = "\r\n"
	}
	lineStart := strings.LastIndex(text[:end], "\n") + 1
	if strings.TrimSpace(text[lineStart:end]) != "" {
		// </Section> shares a line with other markup: the Item goes just before it.
		return []byte(text[:end] + item + text[end:]), false, nil
	}
	indent := text[lineStart:end] + "  "
	if prev := strings.LastIndex(markup[tagEnd:lineStart], "<Item"); prev >= 0 {
		prev += tagEnd
		if from := strings.LastIndex(text[:prev], "\n") + 1; strings.TrimSpace(text[from:prev]) == "" {
			indent = text[from:prev]
		}
	}
	return []byte(text[:lineStart] + indent + item + newline + text[lineStart:]), false, nil
}

// blankValues is markup with every quoted attribute value inside a tag
// turned to spaces, the same length; text between tags is kept.
func blankValues(markup string) string {
	out := []byte(markup)
	inTag, quote := false, byte(0)
	for i := 0; i < len(out); i++ {
		c := out[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				out[i] = ' '
			}
		case inTag && (c == '"' || c == '\''):
			quote = c
		case inTag && c == '>':
			inTag = false
		case !inTag && c == '<':
			inTag = true
		}
	}
	return string(out)
}
