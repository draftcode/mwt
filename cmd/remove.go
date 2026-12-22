// Copyright 2026 Masaya Suzuki
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/draftcode/mwt/internal/git"
	"github.com/draftcode/mwt/internal/workspace"
)

func removeCmd() *cobra.Command {
	var opts struct {
		force        bool
		deleteBranch bool
		yes          bool
	}
	cmd := &cobra.Command{
		Use:     "remove <workspace>",
		Aliases: []string{"rm"},
		Short:   "Remove a workspace and all of its worktrees",
		Args:    cobra.ExactArgs(1),

		ValidArgsFunction: completeWorkspaces,
		RunE: func(cmd *cobra.Command, args []string) error {
			ws, err := workspace.Find(cfg, args[0])
			if err != nil {
				return err
			}

			if blockers := removalBlockers(ws); len(blockers) > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "workspace %s has work that is not on a remote:\n", ws.Name)
				for _, b := range blockers {
					fmt.Fprintf(cmd.ErrOrStderr(), "  %s\n", b)
				}
				if !opts.force {
					return errors.New("refusing to remove; re-run with --force to discard")
				}
			}

			if !opts.yes && !confirm(cmd, fmt.Sprintf("remove %s (%s)?", ws.Root, repoNames(ws))) {
				return errors.New("aborted")
			}

			if err := removeWorkspace(ws, removalOpts{force: opts.force, deleteBranch: opts.deleteBranch}); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "removed %s\n", ws.Root)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&opts.force, "force", "f", false, "remove even with uncommitted or unpushed work")
	cmd.Flags().BoolVar(&opts.deleteBranch, "delete-branch", false, "also delete the workspace branch in each repo")
	cmd.Flags().BoolVarP(&opts.yes, "yes", "y", false, "skip the confirmation prompt")
	return cmd
}

// removalBlockers lists the repos whose worktree holds work that removal would lose.
// A worktree already gone, as a removal that failed partway leaves it, holds none.
func removalBlockers(ws *workspace.Workspace) []string {
	var blockers []string
	for _, r := range ws.Repos {
		if _, err := os.Stat(r.Path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		unpushed, reason, err := git.HasUnpushedWork(r.Path)
		if err != nil {
			blockers = append(blockers, fmt.Sprintf("%s: cannot inspect (%v)", r.Name, err))
			continue
		}
		if unpushed {
			blockers = append(blockers, fmt.Sprintf("%s: %s", r.Name, reason))
		}
	}
	return blockers
}

// removalOpts controls how far removeWorkspace goes.
type removalOpts struct {
	force        bool
	deleteBranch bool
	// forceDeleteBranch uses git branch -D. A squash-merged branch is not an
	// ancestor of its base, so -d refuses to delete it even though the work landed.
	forceDeleteBranch bool
}

// detachRepo removes one worktree of a workspace from its source repo, and the
// branch it was on when opts say so.
func detachRepo(ws *workspace.Workspace, r workspace.Repo, opts removalOpts) error {
	// Read the branch while the worktree still exists, and prefer it over the
	// recorded name: the checked-out branch is the one the removal was judged
	// against, and the recorded one may belong to work that is still live.
	branch := ws.Branch
	if s, err := git.Describe(r.Path); err == nil && s.OnBranch() {
		branch = s.Branch
	}
	// git worktree remove needs the directory to be there. One already gone leaves
	// only the source repo's registration of it, which worktree prune clears.
	if err := git.RemoveWorktree(r.Source, r.Path, opts.force); err != nil {
		if _, statErr := os.Stat(r.Path); statErr == nil {
			return fmt.Errorf("%s: %w", r.Name, err)
		}
		if err := git.PruneWorktrees(r.Source); err != nil {
			return fmt.Errorf("%s: %w", r.Name, err)
		}
	}
	// A branch that is already gone is not an error: the caller acts only when every
	// repo succeeded.
	if opts.deleteBranch && git.BranchExists(r.Source, branch) {
		// git branch -d checks against the branch's upstream or the source repo's
		// HEAD, either of which may lag the remote the branch was merged into.
		flag := "-d"
		if opts.force || opts.forceDeleteBranch || mergedIntoRemote(r.Source, branch) {
			flag = "-D"
		}
		if err := git.RunPassthrough(r.Source, "branch", flag, branch); err != nil {
			return fmt.Errorf("%s: delete branch: %w", r.Name, err)
		}
	}
	return nil
}

// mergedIntoRemote reports whether branch is already part of the remote's default branch.
func mergedIntoRemote(dir, branch string) bool {
	base, err := git.DefaultBase(dir, "")
	return err == nil && strings.Contains(base, "/") && git.IsAncestor(dir, branch, base)
}

// removeRepo detaches one worktree and stops recording it, leaving the rest of the
// workspace in place.
func removeRepo(ws *workspace.Workspace, r workspace.Repo, opts removalOpts) error {
	if err := detachRepo(ws, r, opts); err != nil {
		return err
	}
	kept := make([]workspace.Repo, 0, len(ws.Repos))
	for _, other := range ws.Repos {
		if other.Name != r.Name {
			kept = append(kept, other)
		}
	}
	ws.Repos = kept
	return ws.Save()
}

// removeWorkspace detaches every worktree of a workspace and deletes its root directory.
func removeWorkspace(ws *workspace.Workspace, opts removalOpts) error {
	var errs []error
	for _, r := range ws.Repos {
		if err := detachRepo(ws, r, opts); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	// Nothing that still looks like a repo may be deleted as a plain directory:
	// whatever is left was never detached from its source, so removing it would
	// take the work with it and strand the registration.
	if left, err := leftoverRepos(ws.Root); err != nil {
		return err
	} else if len(left) > 0 {
		return fmt.Errorf("refusing to delete %s: unrecognized worktree(s) remain: %s",
			ws.Root, strings.Join(left, ", "))
	}
	return os.RemoveAll(ws.Root)
}

// leftoverRepos names the directories under root that are still git worktrees.
func leftoverRepos(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && git.IsRepo(filepath.Join(root, e.Name())) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

func confirm(cmd *cobra.Command, prompt string) bool {
	fmt.Fprintf(cmd.ErrOrStderr(), "%s [y/N] ", prompt)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}
