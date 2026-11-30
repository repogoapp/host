package plugins

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The starter loads with the real SDK, with no load error, its read answers,
// its page shows that read, and its own test passes: a change to the SDK that
// breaks the starter fails here rather than for the next person to run it.
func TestCreatedPluginLoadsAndItsTestPasses(t *testing.T) {
	sdkDir := sdk(t)
	s, _ := newService(t, sdkDir)
	root := environment(t, s, sdkDir, nil)
	dir := filepath.Join(root, ".repogo", "plugins")
	// Ends in a quote: the JSON quotes come off, the escaped one stays.
	title := `Bob's & <Co> "Tool"`
	made, err := Create(dir, "my-tool", title, true)
	if err != nil {
		t.Fatal(err)
	}
	if !made.TabMade || made.Page != "~/.repogo/plugins/my-tool/pages/index.ui" || len(made.Files) != 3 {
		t.Fatalf("made = %+v", made)
	}

	list, err := s.List(t.Context(), root, "")
	if err != nil || list.Error != nil {
		t.Fatalf("list: %+v %v", list.Error, err)
	}
	var got Listing
	if err := json.Unmarshal(list.Result, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Plugins) != 1 {
		t.Fatalf("list = %s", list.Result)
	}
	p := got.Plugins[0]
	if p.LoadError != "" || p.Name != "my-tool" || p.Title != title || p.UI != made.Page || p.Page != made.Page {
		t.Fatalf("my-tool = %+v", p)
	}
	status, err := s.Call(t.Context(), root, "my-tool.status", nil, nil, true, Origin{})
	if err != nil || status.Error != nil || !strings.Contains(string(status.Result), `"ok":true`) {
		t.Fatalf("status = %s %+v %v", status.Result, status.Error, err)
	}

	// Its own test, as the user runs it. The installed npm package resolves
	// @repogo/plugins/testing from its dist; this checkout's SDK has no dist,
	// so a tsconfig maps the names to its sources instead.
	tsconfig := `{"compilerOptions":{"paths":{"@repogo/plugins":["` + sdkDir + `/src/index.ts"],"@repogo/plugins/testing":["` + sdkDir + `/src/testing.ts"]}}}`
	if err := os.WriteFile(filepath.Join(dir, "tsconfig.json"), []byte(tsconfig), 0o644); err != nil {
		t.Fatal(err)
	}
	bun, _ := bunPath()
	cmd := exec.CommandContext(t.Context(), bun, "test")
	cmd.Dir = made.Dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bun test: %v\n%s", err, out)
	}
}

func TestCreateRefusesAndWritesNothing(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "taken"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, title string }{
		{"Bad", ""}, {"9lives", ""}, {"has_underscore", ""}, {"../up", ""}, {"", ""},
		{"taken", ""},
		{"two-lines", "a\nb"}, {"binding", "{{x}}"},
	} {
		if _, err := Create(dir, c.name, c.title, true); err == nil {
			t.Errorf("Create(%q, %q) = nil error", c.name, c.title)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		// Create's lock file stays; it's hidden, as the loader skips it.
		if e.Name() != "taken" && e.Name() != ".plugin.ui.lock" {
			t.Fatalf("wrote %s", e.Name())
		}
	}
}

func TestCreateLinksThePluginsTab(t *testing.T) {
	dir := t.TempDir()
	tab := filepath.Join(dir, "plugin.ui")
	existing := "<List>\n  <Section label=\"Plugins\">\n    <Item label=\"Ship\" action=\"page:~/.repogo/plugins/ship/pages/index.ui\"/>\n  </Section>\n  <Section label=\"Other\">\n    <Item label=\"X\"/>\n  </Section>\n</List>\n"
	if err := os.WriteFile(tab, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}
	made, err := Create(dir, "fly", "", true)
	if err != nil || made.TabMade {
		t.Fatalf("made = %+v %v", made, err)
	}
	body, _ := os.ReadFile(tab)
	want := strings.Replace(existing, "  </Section>\n  <Section label=\"Other\">",
		"    <Item icon=\"puzzlepiece.extension.fill\" iconColor=\"blue\" label=\"Fly\" action=\"page:~/.repogo/plugins/fly/pages/index.ui\"/>\n  </Section>\n  <Section label=\"Other\">", 1)
	if string(body) != want {
		t.Fatalf("plugin.ui =\n%s\nwant\n%s", body, want)
	}

	// Already linked (the folder was removed by hand): left as it is.
	if err := os.RemoveAll(filepath.Join(dir, "fly")); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(dir, "fly", "", true); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(tab); string(again) != want {
		t.Fatalf("linked twice:\n%s", again)
	}

	// No page: no pages folder and plugin.ui untouched.
	made, err = Create(dir, "backend", "", false)
	if err != nil || made.Page != "" || len(made.Files) != 2 {
		t.Fatalf("no page = %+v %v", made, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "backend", "pages")); !os.IsNotExist(err) {
		t.Fatalf("pages written without a page: %v", err)
	}
	if again, _ := os.ReadFile(tab); string(again) != want {
		t.Fatalf("plugin.ui changed without a page:\n%s", again)
	}
	if _, err := os.Stat(filepath.Join(dir, "backend", "backend.test.ts")); err != nil {
		t.Fatalf("test not named for the plugin: %v", err)
	}
}

func TestCreateWithAPluginsTabItCantAddTo(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "plugin.ui"), []byte(`<Text>Hi</Text>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(dir, "fly", "", true); err == nil || !strings.Contains(err.Error(), "--no-page") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "fly")); !os.IsNotExist(err) {
		t.Fatalf("wrote the plugin anyway: %v", err)
	}
}

func TestCreateMakesThePluginsTab(t *testing.T) {
	dir := t.TempDir()
	made, err := Create(dir, "notes", "", true)
	if err != nil || !made.TabMade {
		t.Fatalf("made = %+v %v", made, err)
	}
	body, _ := os.ReadFile(filepath.Join(dir, "plugin.ui"))
	if !strings.Contains(string(body), `<Section label="Plugins">`) || !strings.Contains(string(body), `label="Notes" action="page:~/.repogo/plugins/notes/pages/index.ui"`) {
		t.Fatalf("plugin.ui = %s", body)
	}
}

// Comments don't count: a </Section> or a link inside one is skipped, and a
// CRLF file gets a CRLF line.
func TestCreateSkipsCommentsInThePluginsTab(t *testing.T) {
	dir := t.TempDir()
	tab := filepath.Join(dir, "plugin.ui")
	existing := "<!-- <Section></Section> -->\r\n<List>\r\n  <Section>\r\n    <!-- <Item action=\"page:~/.repogo/plugins/fly/pages/index.ui\"/> -->\r\n    <Item label=\"A\"/>\r\n  </Section>\r\n</List>\r\n"
	if err := os.WriteFile(tab, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(dir, "fly", "", true); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(tab)
	want := strings.Replace(existing, "    <Item label=\"A\"/>\r\n",
		"    <Item label=\"A\"/>\r\n    <Item icon=\"puzzlepiece.extension.fill\" iconColor=\"blue\" label=\"Fly\" action=\"page:~/.repogo/plugins/fly/pages/index.ui\"/>\r\n", 1)
	if string(body) != want {
		t.Fatalf("plugin.ui =\n%q\nwant\n%q", body, want)
	}
}

func TestCreateRefusesAnEmptyFirstSection(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "plugin.ui"), []byte("<List><Section label=\"x\"/><Section></Section></List>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(dir, "fly", "", true); err == nil || !strings.Contains(err.Error(), "empty <Section/>") {
		t.Fatalf("err = %v", err)
	}
}

// plugin.ui failing to save takes the plugin back, so trying again works,
// and the old plugin.ui is still whole.
func TestCreateTakesThePluginBackWhenTheTabCantBeSaved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only folder")
	}
	dir := t.TempDir()
	locked := filepath.Join(t.TempDir(), "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	original := "<List>\n  <Section>\n  </Section>\n</List>\n"
	if err := os.WriteFile(filepath.Join(locked, "plugin.ui"), []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(locked, "plugin.ui"), filepath.Join(dir, "plugin.ui")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if _, err := Create(dir, "fly", "", true); err == nil {
		t.Fatal("Create = nil error with plugin.ui unsavable")
	}
	if _, err := os.Stat(filepath.Join(dir, "fly")); !os.IsNotExist(err) {
		t.Fatalf("plugin left behind: %v", err)
	}
	if body, _ := os.ReadFile(filepath.Join(locked, "plugin.ui")); string(body) != original {
		t.Fatalf("plugin.ui = %q", body)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".new-") {
			t.Fatalf("staging folder left: %s", e.Name())
		}
	}
}

// Two Creates at once both end up linked: the lock keeps one from writing
// over the other's plugin.ui.
func TestConcurrentCreatesKeepBothLinks(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "plugin.ui"), []byte("<List>\n  <Section>\n  </Section>\n</List>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	errs := make(chan error, len(names))
	for _, n := range names {
		go func() { _, err := Create(dir, n, "", true); errs <- err }()
	}
	for range names {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	body, _ := os.ReadFile(filepath.Join(dir, "plugin.ui"))
	for _, n := range names {
		if !strings.Contains(string(body), "page:~/.repogo/plugins/"+n+"/pages/index.ui") {
			t.Fatalf("%s lost from plugin.ui:\n%s", n, body)
		}
	}
}

// A </Section> or a page: in an attribute's value isn't markup: the Item goes
// in the real Section, and a link only counts as an action.
func TestCreateSkipsAttributeValuesInThePluginsTab(t *testing.T) {
	dir := t.TempDir()
	tab := filepath.Join(dir, "plugin.ui")
	existing := "<List>\n  <Section label=\"a </Section> b\">\n    <Item label=\"x\" detail=\"page:~/.repogo/plugins/fly/pages/index.ui\"/>\n  </Section>\n</List>\n"
	if err := os.WriteFile(tab, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(dir, "fly", "", true); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(tab)
	want := strings.Replace(existing, "  </Section>\n</List>",
		"    <Item icon=\"puzzlepiece.extension.fill\" iconColor=\"blue\" label=\"Fly\" action=\"page:~/.repogo/plugins/fly/pages/index.ui\"/>\n  </Section>\n</List>", 1)
	if string(body) != want {
		t.Fatalf("plugin.ui =\n%s\nwant\n%s", body, want)
	}
}

func TestCreateRefusesADanglingPluginsTabLink(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "gone.ui"), filepath.Join(dir, "plugin.ui")); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(dir, "fly", "", true); err == nil || !strings.Contains(err.Error(), "isn't there") {
		t.Fatalf("err = %v", err)
	}
	if info, err := os.Lstat(filepath.Join(dir, "plugin.ui")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("plugin.ui link replaced: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "fly")); !os.IsNotExist(err) {
		t.Fatalf("plugin written: %v", err)
	}
}

// A run cut off after plugin.ui was saved, before the plugin moved in, is
// finished by running it again: the link is kept, not added twice.
func TestCreateAgainAfterACutOffRun(t *testing.T) {
	dir := t.TempDir()
	tab := filepath.Join(dir, "plugin.ui")
	linked := "<List>\n  <Section>\n    <Item label=\"Fly\" action=\"page:~/.repogo/plugins/fly/pages/index.ui\"/>\n  </Section>\n</List>\n"
	if err := os.WriteFile(tab, []byte(linked), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(dir, "fly", "", true); err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(tab); string(body) != linked {
		t.Fatalf("plugin.ui = %s", body)
	}
	if _, err := os.Stat(filepath.Join(dir, "fly", "pages", "index.ui")); err != nil {
		t.Fatal(err)
	}
}
