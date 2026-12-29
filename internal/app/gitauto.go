package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/Ciao1019/ArcMD/internal/i18n"
	"github.com/Ciao1019/ArcMD/internal/space"
	"github.com/Ciao1019/ArcMD/internal/spacegit"
	"github.com/egoist/mygo/ui"
)

// gitAutoCommitTitle is the commit message of a scheduled auto-commit.
const gitAutoCommitTitle = "自动提交"

// gitAutoPushTimeout bounds one auto-push so a slow network cannot keep the
// background auto-commit running forever.
const gitAutoPushTimeout = time.Minute

// gitAutoSaveDelay is how long after a save the post-save auto-commit waits
// for more edits, matching the cloud sync plugin's save trigger.
const gitAutoSaveDelay = 15 * time.Second

// gitAutoCommitChanged resets the schedule after the auto-commit preferences
// changed, and saves them.
func (a *App) gitAutoCommitChanged() {
	p := &a.gitPanel
	p.autoNext, p.autoSaveArm, p.autoSaveDue = time.Time{}, false, time.Time{}
	a.savePrefs()
}

// onGitDocumentSaved arms the 15-second post-save auto-commit when enabled for
// the repository that holds spaceID.
func (a *App) onGitDocumentSaved(spaceID string) {
	if a.prefs == nil || !a.prefs.GitAutoCommit || a.prefs.NoGitAutoCommitOnSave || spaceID == "" || spaceID == space.ExternalID {
		return
	}
	sp := a.state.Get(spaceID)
	if sp == nil || sp.IsExternal() {
		return
	}
	root, _ := a.gitPlaceOf(sp)
	if root == "" || !spacegit.IsRepo(root) {
		return
	}
	a.gitPanel.autoSaveArm = true
}

// gitAutoCommitTick runs timer and post-save auto-commits for every managed
// repository. It is called from maintainWindow, like the other background
// timers.
func (a *App) gitAutoCommitTick() {
	c := ui.Current()
	p := &a.gitPanel
	if a.prefs == nil || !a.prefs.GitAutoCommit {
		p.autoNext, p.autoSaveArm, p.autoSaveDue = time.Time{}, false, time.Time{}
		return
	}
	now := c.Now()
	if p.autoSaveArm {
		p.autoSaveArm = false
		p.autoSaveDue = now.Add(gitAutoSaveDelay)
	}
	every := time.Duration(a.prefs.EffectiveGitAutoCommitInterval()) * time.Minute
	if p.autoNext.IsZero() {
		p.autoNext = now.Add(every)
	}
	saveOn := !a.prefs.NoGitAutoCommitOnSave
	if !saveOn {
		p.autoSaveDue = time.Time{}
	}
	saveDue := saveOn && !p.autoSaveDue.IsZero() && !now.Before(p.autoSaveDue)
	timerDue := !now.Before(p.autoNext)
	if saveDue || timerDue {
		if p.autoRunning {
			a.wakeModelAfter(time.Second)
			return
		}
		if saveDue {
			p.autoSaveDue = time.Time{}
		}
		p.autoNext = now.Add(every)
		a.gitAutoCommitNow()
	}
	wait := p.autoNext.Sub(now)
	if saveOn && !p.autoSaveDue.IsZero() {
		if w := p.autoSaveDue.Sub(now); w < wait {
			wait = w
		}
	}
	if wait > 0 {
		a.wakeModelAfter(wait)
	}
}

// autoCommitRoots returns every distinct repository root that holds spaces,
// including the shared repository.
func (a *App) autoCommitRoots() []string {
	if a == nil || a.state == nil {
		return nil
	}
	seen := map[string]bool{}
	var roots []string
	add := func(root string) {
		if root == "" {
			return
		}
		root = filepath.Clean(root)
		if seen[root] {
			return
		}
		seen[root] = true
		roots = append(roots, root)
	}
	for _, sp := range a.state.Spaces {
		root, _ := a.gitPlaceOf(sp)
		add(root)
	}
	if a.gitPanel.way == gitShared {
		if main := a.gitMain(); main != "" && spacegit.IsRepo(main) {
			add(main)
		}
	}
	slices.Sort(roots)
	return roots
}

// gitAutoCommitNow saves open documents and commits pending changes in every
// managed repository. When auto-push is on it also pushes branches with local
// commits, retrying failed or skipped pushes on the next interval.
// Repositories with a pending merge, another running operation, or nothing to
// commit are left alone.
func (a *App) gitAutoCommitNow() {
	p := &a.gitPanel
	if p.autoRunning || a.prefs == nil || !a.prefs.GitAutoCommit {
		return
	}
	p.ensure()
	active := a.gitRoot()
	push := !a.prefs.NoGitAutoPush
	type autoJob struct {
		root string
		cfg  spacegit.RemoteConfig
	}
	var jobs []autoJob
	for _, root := range a.autoCommitRoots() {
		if !spacegit.IsRepo(root) || !spacegit.MergeSince(root).IsZero() || p.running[root] > 0 {
			continue
		}
		if root == active && ((p.busy != gitIdle && p.busy != gitReading) || p.reading != 0) {
			continue
		}
		if a.gitShares(root) {
			if _, err := os.Stat(filepath.Join(root, spacegit.SpacesManifestFile)); err == nil {
				_, _ = a.writeGitSpacesManifest()
			}
		}
		if !a.flushGitRoot(root) {
			continue
		}
		job := autoJob{root: root}
		if push {
			job.cfg = a.loadGitRemoteConfigForRoot(root)
		}
		jobs = append(jobs, job)
	}
	if len(jobs) == 0 {
		return
	}
	ready := make([]string, len(jobs))
	for i, job := range jobs {
		ready[i] = job.root
	}
	p.autoRunning = true
	p.autoRoots = ready
	title, now := i18n.T(gitAutoCommitTitle), a.gitNow()
	a.inBackground(func() func() {
		var touched []string
		mark := func(root string) {
			if !slices.Contains(touched, root) {
				touched = append(touched, root)
			}
		}
		for _, job := range jobs {
			root := job.root
			snap, err := spacegit.Status(root)
			if err != nil || !snap.IsRepo || snap.PendingMerge != nil {
				continue
			}
			if len(snap.Changes) > 0 {
				if _, err := spacegit.CommitAll(root, title, "", "", ""); err != nil {
					continue
				}
				mark(root)
				snap, err = spacegit.Status(root)
				if err != nil {
					continue
				}
			}
			if !push || !snap.HasHead || snap.Detached || snap.RemoteURL == "" {
				continue
			}
			tl, err := spacegit.BuildTimeline(root, 1)
			if err != nil || tl.Ahead == 0 && tl.Published {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), gitAutoPushTimeout)
			_, err = spacegit.Push(ctx, root, job.cfg)
			cancel()
			if err != nil {
				continue
			}
			remote := job.cfg.Name
			if remote == "" {
				remote = snap.RemoteName
			}
			_ = spacegit.LogActivity(root, spacegit.Activity{
				Kind: spacegit.ActivityPush, When: now, Branch: snap.Branch, Remote: remote, Count: tl.Ahead, Head: snap.HeadHash,
			})
			mark(root)
		}
		return func() {
			p.autoRunning = false
			p.autoRoots = nil
			if slices.Contains(touched, a.gitRoot()) {
				a.refreshGitState(p.open)
			}
			a.gitRest()
		}
	})
}
