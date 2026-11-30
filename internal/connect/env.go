package connect

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/git"
)

// An env key: one secret step, saved as a line of a dotenv file the host finds.

func (s *Service) envStatus(project string, key envKey, c *Connection) error {
	file, err := s.resolve(project, key)
	if err != nil {
		return err
	}
	c.Destination, c.Status = file.Destination, Missing
	if hasKey(file.Path, key.Name) {
		c.Status = Configured
	}
	return nil
}

func (s *Service) startEnv(ctx context.Context, f *flow, note, help string) error {
	file, err := s.resolve(f.project, f.target.Env)
	if err != nil {
		return err
	}
	name := f.target.Env.Name
	f.Destination, f.envPath = file.Destination, file.Path
	// Set already: the sheet opens on Connected, where it can be removed.
	if hasKey(file.Path, name) {
		f.end(Succeeded, "", s.d.Now())
		return nil
	}
	f.Step = &Step{ID: "secret", Kind: StepSecret, Label: name, Name: name, Note: note, HelpURL: help,
		Warning: s.committable(ctx, file.Path)}
	return nil
}

// disconnectEnv has an `agent:` key's CLI stop using it, then removes the
// key's lines from the file the flow saved to. A CLI that can't let go keeps
// the key, so the sheet can try again.
func (s *Service) disconnectEnv(ctx context.Context, f flow) error {
	file, err := s.samePath(f)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if file.agent != "" {
		if err := s.d.CLIs.ForgetAPIKey(ctx, file.agent); err != nil {
			return err
		}
	}
	return removeKey(f.envPath, f.target.Env.Name)
}

// committable warns when git would pick the file up: it is tracked, or not
// ignored. Outside a repository, or one git can't read here, says nothing.
func (s *Service) committable(ctx context.Context, path string) string {
	root := git.Root(filepath.Dir(path))
	if root == "" {
		return ""
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return ""
	}
	ignored, err := s.d.Ignored(ctx, root, []string{rel})
	if err != nil || ignored[rel] {
		return ""
	}
	return filepath.Base(path) + " isn't ignored by git, so the key could be committed."
}

// submitEnv saves the key, then hands an `agent:` key to its CLI; a CLI
// that refuses it leaves the file as it was.
func (s *Service) submitEnv(ctx context.Context, f flow, value string) error {
	s.d.Redact.Add(value)
	file, err := s.samePath(f)
	if err != nil {
		return err
	}
	if file.agent != "" {
		// An API key is one token; what a paste adds around it isn't the key.
		value = strings.TrimSpace(value)
		s.d.Redact.Add(value)
		if value == "" || strings.ContainsFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return ErrInvalid.Errorf("an API key is one line with no spaces")
		}
	}
	line, err := envLine(f.target.Env.Name, value)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	before, readErr := os.ReadFile(f.envPath)
	if err := writeKey(f.envPath, f.target.Env.Name, line); err != nil {
		return err
	}
	if file.agent == "" {
		return nil
	}
	if err := s.d.CLIs.UseAPIKey(ctx, file.agent, value); err != nil {
		if readErr == nil {
			apphome.WriteFile(f.envPath, before, 0o600)
		} else {
			removeKey(f.envPath, f.target.Env.Name)
		}
		return ErrInvalid.Errorf("%s", s.d.Redact.Text(err.Error()))
	}
	return nil
}

// samePath refuses a file that now resolves somewhere other than where the
// sheet said (a folder swapped for a link), so a write or removal goes there
// or nowhere.
func (s *Service) samePath(f flow) (envFile, error) {
	file, err := s.resolve(f.project, f.target.Env)
	if err != nil {
		return envFile{}, err
	}
	if file.Path != f.envPath {
		return envFile{}, errRefused.Errorf("where this is saved has changed; start again")
	}
	return file, nil
}
