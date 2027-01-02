package git

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/errkind"
)

var errNoRemoteBranch = errkind.New(errkind.Invalid, "git: this branch has no copy on a remote to start from")

// Fetched is a fetch of one branch's remote copy.
type Fetched struct {
	Fetched bool   `json:"fetched" doc:"Whether the copy is now the remote's; false when the remote can't be reached or the branch has no copy there"`
	Status  Status `json:"status" doc:"The project's status afterwards"`
}

// Fetch updates the remote copy of branch, or of the one path is on, which
// changes no file and no branch here. A remote out of reach is not an error:
// the copy stays as of the last fetch.
func (s *Service) Fetch(ctx context.Context, path, branch string) (Fetched, error) {
	dir, err := s.paths.Contain(path)
	if err != nil {
		return Fetched{}, err
	}
	if branch != "" {
		if err := branchName(ctx, dir, branch); err != nil {
			return Fetched{}, err
		}
	}
	var out Fetched
	if remote, ok := remoteBranchOf(ctx, dir, branch); ok {
		out.Fetched = s.fetches.wait(ctx, dir, remote)
	}
	out.Status = s.status(ctx, path)
	return out, nil
}

// startRef is the ref a new worktree starts from.
func (s *Service) startRef(ctx context.Context, path string, from WorktreeFrom) (string, error) {
	dir, err := s.paths.Contain(path)
	if err != nil {
		return "", err
	}
	local := "HEAD"
	if from.Branch != "" {
		if err := branchName(ctx, dir, from.Branch); err != nil {
			return "", err
		}
		local = "refs/heads/" + from.Branch
	}
	if from.Start == StartLocal {
		return local, nil
	}
	remote, ok := remoteBranchOf(ctx, dir, from.Branch)
	if !ok {
		if from.Start == StartAuto {
			return local, nil
		}
		return "", errNoRemoteBranch
	}
	// Nothing to fetch for a start that won't be from the remote. Counted again
	// after: a branch rewritten there can leave commits only here.
	unpushed := func() bool {
		ahead, _, err := apart(ctx, dir, local, remote)
		return from.Start == StartAuto && err == nil && ahead > 0
	}
	if unpushed() {
		return local, nil
	}
	s.fetches.wait(ctx, dir, remote)
	if unpushed() {
		return local, nil
	}
	return remote.ref(), nil
}

// apart counts the commits ref has that the remote copy lacks, and the reverse.
func apart(ctx context.Context, dir, ref string, remote remoteBranch) (ahead, behind int, err error) {
	counts, err := run(ctx, dir, "rev-list", "--left-right", "--count", remote.ref()+"..."+ref, "--")
	if err != nil {
		return 0, 0, err
	}
	if _, err := fmt.Sscan(counts, &behind, &ahead); err != nil {
		return 0, 0, fmt.Errorf("git: count commits against %s: %w", remote.name(), err)
	}
	return ahead, behind, nil
}

// remoteBranch is a branch on a remote, and the name its copy has here.
type remoteBranch struct {
	remote string // origin
	merge  string // refs/heads/main, on the remote
	local  string // main, under refs/remotes/<remote>/
}

func (b remoteBranch) ref() string { return "refs/remotes/" + b.name() }

// name is how git and a person say it: origin/main.
func (b remoteBranch) name() string { return b.remote + "/" + b.local }

// remoteBranchOf is the remote copy of a branch, as Branches names it, or of
// the one dir is on when name is empty: the one it follows, else its name on
// origin. None for a detached HEAD, and for a branch never pushed or fetched.
func remoteBranchOf(ctx context.Context, dir, name string) (remoteBranch, bool) {
	if name == "" {
		head, err := run(ctx, dir, "symbolic-ref", "--quiet", "--short", "HEAD")
		if name = strings.TrimSpace(head); err != nil || name == "" {
			return remoteBranch{}, false
		}
	}
	exists := func(b remoteBranch) bool {
		_, err := resolve(ctx, dir, b.ref()+"^{commit}")
		return err == nil
	}
	out, _ := run(ctx, dir, "for-each-ref",
		"--format=%(refname)\t%(upstream)\t%(upstream:remotename)\t%(upstream:remoteref)", "refs/heads/"+name)
	fields := strings.Split(strings.TrimSuffix(out, "\n"), "\t")
	if len(fields) < 4 {
		// Only on a remote: origin/name itself.
		branch, ok := onRemote(ctx, dir, name)
		return branch, ok && exists(branch)
	}
	// A branch can follow another one here (remote "."), which is no remote.
	branch := remoteBranch{remote: fields[2], merge: fields[3]}
	local, ok := strings.CutPrefix(fields[1], "refs/remotes/"+branch.remote+"/")
	if ok && branch.remote != "" && strings.HasPrefix(branch.merge, "refs/heads/") {
		if branch.local = local; exists(branch) {
			return branch, true
		}
	}
	branch = remoteBranch{remote: "origin", merge: "refs/heads/" + name, local: name}
	return branch, exists(branch)
}

// onRemote splits origin/fix/login into its remote and branch. A remote's own
// name can hold a slash, so the longest that fits is it.
func onRemote(ctx context.Context, dir, name string) (remoteBranch, bool) {
	remotes, _ := run(ctx, dir, "remote")
	var found remoteBranch
	for _, remote := range strings.Fields(remotes) {
		if local, ok := strings.CutPrefix(name, remote+"/"); ok && len(remote) > len(found.remote) {
			found = remoteBranch{remote: remote, merge: "refs/heads/" + local, local: local}
		}
	}
	return found, found.remote != ""
}

const (
	// fetchWait is how long a caller holds on before using the last copy. The
	// fetch goes on, for whoever asks next.
	fetchWait = 10 * time.Second
	// A fetch this recent is not repeated: picking a worktree and sending the
	// message moments later need one. A failed one is retried sooner.
	fetchFresh  = time.Minute
	fetchFailed = 20 * time.Second
)

// fetches are the last fetch of each remote branch, so that several callers
// share one.
type fetches struct {
	mu   sync.Mutex
	last map[string]*fetch
}

type fetch struct {
	done chan struct{}
	// Set before done closes.
	ended time.Time
	err   error
}

// recent is whether f still answers for the remote: running, or just ended.
func (f *fetch) recent() bool {
	select {
	case <-f.done:
	default:
		return true
	}
	if f.err != nil {
		return time.Since(f.ended) < fetchFailed
	}
	return time.Since(f.ended) < fetchFresh
}

func fetchKey(dir string, b remoteBranch) string { return Common(Root(dir)) + "\x00" + b.ref() }

// wait fetches b, or joins the fetch under way, for up to fetchWait, and
// reports whether its copy here is now the remote's.
func (fs *fetches) wait(ctx context.Context, dir string, b remoteBranch) bool {
	key := fetchKey(dir, b)
	fs.mu.Lock()
	f := fs.last[key]
	if f == nil || !f.recent() {
		f = &fetch{done: make(chan struct{})}
		if fs.last == nil {
			fs.last = map[string]*fetch{}
		}
		fs.last[key] = f
		go func() {
			// Forced, as the remote's own settings have it: a rewritten branch
			// is still the one to start from. Only this branch, so it's quick.
			_, f.err = runTimeout(context.WithoutCancel(ctx), dir, networkTimeout, "fetch", "--no-tags",
				"--no-recurse-submodules", b.remote, "+"+b.merge+":"+b.ref())
			f.ended = time.Now()
			close(f.done)
		}()
	}
	fs.mu.Unlock()
	timer := time.NewTimer(fetchWait)
	defer timer.Stop()
	select {
	case <-f.done:
		return f.err == nil
	case <-timer.C:
	case <-ctx.Done():
	}
	return false
}
