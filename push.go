package main

import (
	"context"
	"fmt"
	"io/ioutil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(pushCmd)
	pushCmd.Flags().IntVarP(&pushConcurrency, `parallel`, `j`, 1, `Maximum number of stores to transfer to concurrently`)
	deployCmd.Flags().IntVarP(&pushConcurrency, `parallel`, `j`, 1, `Maximum number of stores to transfer to concurrently`)
}

// pushConcurrency bounds how many stores may be transferred to at once. A value
// of 1 (the default) pushes to each store serially.
var pushConcurrency = 1

var pushCmd = &cobra.Command{
	Use:   `push <instance-pattern>...`,
	Short: `Pushes built systems to stores`,
	Long: `Push will transfer NixOS systems to remote stores for deployment.

At least one instance pattern is required; pass '*' to push to every instance.`,
	Args: requireInstancePatterns,
	RunE: runPush,
}

func runPush(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	instances, err := inv.matchInstances(args...)
	if err != nil {
		return err
	}
	systems := inv.instanceSystems(instances...)
	err = inv.build(ctx, systems...)
	if err != nil {
		return err
	}
	//TODO: let users specify a path to push.
	err = inv.push(ctx, instances, ``)
	if err != nil {
		return err
	}
	return nil
}

// push pushes a path to each instance, caching the paths in the instance stores as necessary.  If a path is an empty
// string, the system path for the instance will be used.
func (inv *Inventory) push(ctx context.Context, instances []string, paths ...string) error {
	err := generateSshConfig(ctx)
	if err != nil {
		return err
	}

	type push struct {
		Path  string
		Store string
	}
	pushes := make([]push, 0, len(instances)*2)
	added := make(map[push]struct{}, cap(pushes))
	stores := make([]string, 0, cap(pushes))
	jobs := make(map[string][]string, cap(stores))

	addPush := func(path, store string) {
		item := push{path, store}
		if _, dup := added[item]; dup {
			return
		}
		added[item] = struct{}{}
		pushes = append(pushes, item)
		job, ok := jobs[store]
		if !ok {
			job = make([]string, 0, len(instances))
			stores = append(stores, store)
		}
		job = append(job, path)
		jobs[store] = job
	}

	for _, instance := range instances {
		cfg := inv.Instances[instance]
		for _, path := range paths {
			if path == `` {
				path = inv.Systems[cfg.System].Result
			}
			if path == `` {
				continue // no system, no path, nothing to do.
			}
			if cfg.Store != `` {
				addPush(path, cfg.Store)
			}
			addPush(path, `ssh://`+instance)
		}
	}

	concurrency := pushConcurrency
	if concurrency < 1 {
		concurrency = 1
	}

	// Bound the number of concurrent transfers with a semaphore. Every store is
	// attempted regardless of whether others fail; failures are reported as they
	// occur and the returned error is a summary count.
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	var failed int64

	for _, store := range stores {
		sem <- struct{}{}
		wg.Add(1)
		go func(store string) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := inv.pushNixPaths(ctx, store, jobs[store]...); err != nil {
				warn(ctx, `%v while pushing to %q`, err, store)
				atomic.AddInt64(&failed, 1)
			}
		}(store)
	}
	wg.Wait()

	if failed > 0 {
		return fmt.Errorf(`%d of %d pushes failed`, failed, len(stores))
	}
	return nil
}

func (inv *Inventory) pushNixPaths(ctx context.Context, store string, paths ...string) error {
	err := inv.realiseNixPaths(ctx, store, paths...)
	if err == nil {
		return nil // no reason to copy.
	}
	paths = uniqueStrings(paths)
	args := make([]string, 0, len(paths)+8)
	args = append(
		args, `copy`,
		`--extra-experimental-features`, `nix-command`,
		`--to`, store, `--substitute-on-destination`,
	)
	opts := os.Getenv("NIX_COPYOPTS") //TODO: DOC this and NIX_SSHOPTS
	if opts != `` {
		args = append(args, strings.Split(opts, " ")...)
	}
	args = append(args, paths...)

	inform(ctx, `running nix %v`, strings.Join(args, " "))
	cmd := exec.CommandContext(ctx, `nix`, args...)
	cmd.Env = append(os.Environ(), `NIX_SSHOPTS=-F `+filepath.Join(tmp, `ssh_config`)+` `+os.Getenv(`NIX_SSHOPTS`))
	cmd.Stderr = os.Stderr
	cmd.Stdout = os.Stdout
	return cmd.Run()
}

// realiseNixPaths will attempt to realise the specified paths on the remote store prior to copying them if the remote
// store is ssh or ssh-ng.  (If this works, we do not need to actually do the copy.)
func (inv *Inventory) realiseNixPaths(ctx context.Context, store string, paths ...string) error {
	u, err := url.Parse(store)
	if err != nil {
		return err
	}
	switch u.Scheme {
	case `ssh`, `ssh-ng`:
		hostname := u.Hostname()
		command := make([]string, 0, len(paths)+8)
		// A failed substitution leaves a negative narinfo cache entry behind (default TTL one hour) that would make
		// every retry fail without asking the substituter again; ignore it so a re-run can recover.
		command = append(command, `nix-store`, `--option`, `narinfo-cache-negative-ttl`, `0`, `--realise`)
		command = append(command, paths...)
		inform(ctx, `trying ssh %v %v`, hostname, strings.Join(command, " "))

		// NOTE: We do not support the full plethora of ad-hoc ssh features that might be in this URL.
		return runCommandOn(ctx, hostname, command)
	default:
		return fmt.Errorf(`cannot realise on %q`, store)
	}
}

func uniqueStrings(seq []string) []string {
	seen := make(map[string]struct{}, len(seq))
	ret := make([]string, 0, len(seq))
	for _, item := range seq {
		if _, dup := seen[item]; dup {
			continue
		}
		seen[item] = struct{}{}
		ret = append(ret, item)
	}
	return ret
}

func generateSshConfig(ctx context.Context) error {
	generateSshConfigOnce.Do(func() {
		generateSshConfigErr = ioutil.WriteFile(filepath.Join(tmp, `ssh_config`), []byte(inv.SSH), 0600)
	})
	return generateSshConfigErr
}

var generateSshConfigOnce sync.Once
var generateSshConfigErr error
