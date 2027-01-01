// Package testkit groups the daemon's shared test infrastructure and holds the
// few helpers that need no package of their own. Only _test.go files (and other
// testkit packages) may import it or its subpackages; production code never does.
//
//   - gitrepo: throwaway Git repositories copied from a per-process template.
//   - statetest: a fresh state.Store, enrollment, worktree and admitted writer.
//   - controltest: the contractfake Control wired to a test, with scripted replies.
//   - phxtest: a phx.Socket over contractfake.Phoenix with server pushes.
//   - childproc: the test binary re-executed as a scripted child process or CLI.
//   - adaptertest: transcripts, a reader and a collector engine for adapter tests.
//
// The subpackages are separate so that each pulls in only what it fakes. An
// in-package test cannot import a subpackage that depends on the package under
// test (for example statetest from package state); use an external _test
// package there. Helpers that serve a single package stay in its _test.go files.
package testkit
