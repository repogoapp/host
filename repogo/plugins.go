package main

import (
	"context"
	"flag"
	"fmt"
	"path/filepath"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/plugins"
)

// pluginsCommand lists the environment's plugins with any load error, or with
// new, writes a plugin from the starter. new only writes files, so it works
// with the host stopped; the host picks the plugin up on its next look.
func pluginsCommand(ctx context.Context, fs *flag.FlagSet, args []string) error {
	switch {
	case len(args) == 0:
		return listPlugins(ctx)
	case len(args) == 2 && args[0] == "new":
		return newPlugin(args[1], flagString(fs, "title"), !flagBool(fs, "no-page"))
	}
	return fmt.Errorf("usage: repogo plugins [new <name> [--title T] [--no-page]]")
}

func listPlugins(ctx context.Context) error {
	var list plugins.Listing
	if err := call(ctx, "plugins.list", map[string]string{}, &list); err != nil {
		return err
	}
	if list.Error != "" {
		return fmt.Errorf("%s", list.Error)
	}
	if len(list.Plugins) == 0 {
		fmt.Println("No plugins yet. Start one with repogo plugins new <name>.")
		return nil
	}
	for _, p := range list.Plugins {
		if p.LoadError != "" {
			fmt.Printf("  %s  failed to load: %s\n", p.Name, p.LoadError)
			continue
		}
		fmt.Printf("  %s  %d methods\n", p.Name, len(p.Methods))
	}
	return nil
}

func newPlugin(name, title string, page bool) error {
	dir, err := apphome.Path("plugins")
	if err != nil {
		return err
	}
	made, err := plugins.Create(dir, name, title, page)
	if err != nil {
		return err
	}
	fmt.Printf("Made %s:\n", made.Dir)
	for _, f := range made.Files {
		rel, _ := filepath.Rel(made.Dir, f)
		fmt.Printf("  %s\n", rel)
	}
	switch {
	case made.Page == "":
		fmt.Println("No page, so it isn't in the Plugins tab.")
	case made.TabMade:
		fmt.Println("Made plugin.ui, the Plugins tab, with a link to its page.")
	default:
		fmt.Println("Linked its page from plugin.ui, the Plugins tab.")
	}
	fmt.Printf("Its read: %s.status. Edit app.ts, then run bun test in %s.\n", name, made.Dir)
	if !made.SDKInstalled {
		// The host runs it either way; only the test and editor types need the package.
		fmt.Printf("Its test imports @repogo/plugins/testing: install or update it once with cd %s && bun add -d @repogo/plugins@latest\n", filepath.Dir(made.Dir))
	}
	return nil
}
