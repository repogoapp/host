package clitool

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// APIKey signs a CLI in with a key the user saved through a Connect sheet
// (scope agent:<kind>) instead of its browser sign-in. The key is saved in
// KeyDir, and the CLI is told the way it expects.
type APIKey struct {
	// Name is the variable the key is saved as: ANTHROPIC_API_KEY.
	Name string
	// Use points the CLI at the saved key; Forget undoes only what Use did.
	Use    func(ctx context.Context, k KeyUse) error
	Forget func(ctx context.Context, k KeyUse) error
	// InUse reports that the CLI takes its key the way Use set, for a CLI
	// whose sign-in files don't show it; nil leaves it to AuthPaths.
	InUse func(config string) bool
}

// KeyUse is what Use and Forget work on: the CLI's binary ("" for Forget
// when it's gone) and config folder, the dotenv file the key is saved in,
// and the key itself (empty for Forget).
type KeyUse struct {
	Binary, Config, File, Value string
}

// KeyTarget is where a CLI's key is saved: its variable, the CLI's name for
// the sheet, and the dotenv file.
type KeyTarget struct {
	Variable, Tool, File string
}

// APIKeyOf is where kind's key is saved. An error says why it can't take one
// here: it takes none, or isn't installed.
func (in *Inventory) APIKeyOf(kind string) (KeyTarget, error) {
	t, ok := in.Lookup(kind)
	if !ok || t.Spec.APIKey == nil || in.KeyDir == "" {
		return KeyTarget{}, fmt.Errorf("%w %q takes no API key here", ErrUnknownTool, kind)
	}
	home, _ := os.UserHomeDir()
	if FindBinary(t.Spec, home) == "" {
		return KeyTarget{}, fmt.Errorf("%s isn't installed on this environment", t.Name)
	}
	return KeyTarget{Variable: t.Spec.APIKey.Name, Tool: t.Name, File: in.keyFile(kind)}, nil
}

func (in *Inventory) keyFile(kind string) string { return filepath.Join(in.KeyDir, kind+".env") }

// UseAPIKey signs kind in with the key just saved in its file.
func (in *Inventory) UseAPIKey(ctx context.Context, kind, value string) error {
	t, ok := in.Lookup(kind)
	if !ok || t.Spec.APIKey == nil {
		return fmt.Errorf("%w %q takes no API key", ErrUnknownTool, kind)
	}
	home, _ := os.UserHomeDir()
	binary := FindBinary(t.Spec, home)
	if binary == "" {
		return fmt.Errorf("%s isn't installed on this environment", t.Name)
	}
	defer in.changed()
	return t.Spec.APIKey.Use(ctx, KeyUse{Binary: binary, Config: t.Home, File: in.keyFile(kind), Value: value})
}

// ForgetAPIKey undoes UseAPIKey, before the key's line is removed. It works
// with the CLI uninstalled too, as far as the CLI's files allow.
func (in *Inventory) ForgetAPIKey(ctx context.Context, kind string) error {
	t, ok := in.Lookup(kind)
	if !ok || t.Spec.APIKey == nil {
		return fmt.Errorf("%w %q takes no API key", ErrUnknownTool, kind)
	}
	defer in.changed()
	return in.forgetKey(ctx, t)
}

func (in *Inventory) forgetKey(ctx context.Context, t Tool) error {
	home, _ := os.UserHomeDir()
	return t.Spec.APIKey.Forget(ctx, KeyUse{Binary: FindBinary(t.Spec, home), Config: t.Home, File: in.keyFile(t.Kind)})
}

// dropSavedKey is part of signing out: the CLI stops using a saved key and
// the key is deleted, so the sign-out holds and Connect shows it missing.
func (in *Inventory) dropSavedKey(ctx context.Context, t Tool) error {
	if t.Spec.APIKey == nil || in.KeyDir == "" {
		return nil
	}
	if _, err := os.Stat(in.keyFile(t.Kind)); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := in.forgetKey(ctx, t); err != nil {
		return err
	}
	return os.Remove(in.keyFile(t.Kind))
}
