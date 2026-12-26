// Package podtool runs the web search in a rented pod: a container that can start no other, with the miner in it and the miner's
// secrets in its environment. Each program of the search gets a user number that is nobody else's, an environment of its own and,
// but for the door, no socket beside the Unix ones. The search tool, SearXNG, also takes the folder with the files of its image for
// its root. This program stays beside them: it stops one that takes too much, and starts it again.
package podtool

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"syscall"
	"time"
)

// The words of dendra-miner that call this package.
const (
	Verb    = "search-tool" // Run: the search tool alone. The program also calls itself with it, to become any of the three.
	PodVerb = "search-pod"  // Pod: the whole search
)

const (
	// The users of the three programs. A common number such as 65533 would not do: the kernel's limit on threads counts a number
	// over the whole host, and the containers of other customers are on it.
	SearcherUser = 47131
	DoorUser     = 47132
	User         = 47133 // the search tool's

	threadsMax   = 64   // of all the processes of a program
	threadsHost  = 1024 // what the kernel refuses to go over, between two looks. Other pods of Dendra on this host are in its count
	openMax      = 256  // files that one process holds open: the tool holds about 30
	fileMax      = 16 << 20
	namelessMax  = fileMax   // files that they hold open and that no folder shows any more
	nameCost     = 4 << 10   // what a file, a folder or a link counts for at least: an empty one takes room on a disk too
	socketsMax   = 1 << 20   // a folder made for one socket
	memoryMax    = 256 << 20 // of all the processes of a program: the tool's use 130 MB, pages that two of them share counted twice
	addressesMax = 1 << 30   // of one process of the tool, against one that grows fast between two looks: the largest uses 500 MB

	between    = 250 * time.Millisecond // two looks at what it takes
	pauseFirst = 5 * time.Second        // before it is started again, doubled each time it ends
	pauseMost  = 5 * time.Minute        // up to this. One that ran for longer begins with the first pause again
)

const toolRoot = "/opt/search-tool"

// Run keeps the search tool running until ctx ends. An error says why it cannot run in this pod: the search then has its open
// sources only. What the tool prints is dropped, because the words of a reader are in it.
func Run(ctx context.Context, args []string, say io.Writer) error {
	f := flag.NewFlagSet(Verb, flag.ContinueOnError)
	f.SetOutput(say)
	root := f.String("root", toolRoot, "the folder with the files of the search tool's image")
	inside := f.String("inside", "", "become this program: only dendra-miner calls itself with it")
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if f.NArg() != 0 {
		return fmt.Errorf("it takes no argument beside its options, and was given %d: remove them", f.NArg())
	}
	if *inside != "" {
		return become(*inside)
	}
	return keepTool(ctx, *root, say)
}

// passes tells the errors that a pod gets over: a disk that is full for now, and a folder that somebody removed, which the next start
// makes again.
func passes(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) || errors.Is(err, fs.ErrNotExist)
}

// again runs a program until ctx ends or until it cannot run here, and waits longer each time it ends.
func again(ctx context.Context, name string, say io.Writer, run func() (string, error)) error {
	wait := pauseFirst
	for {
		began := time.Now()
		why, err := run()
		if err != nil && !passes(err) || ctx.Err() != nil {
			return err
		}
		if time.Since(began) > pauseMost {
			wait = pauseFirst
		}
		if err != nil {
			why, wait = fmt.Sprintf("does not run for now, %v", err), pauseMost
		}
		fmt.Fprintf(say, "the %s %s: it starts again in %s\n", name, why, wait)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		wait = min(2*wait, pauseMost)
	}
}
