package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

type Streams struct {
	In          io.Reader
	Out         io.Writer
	Err         io.Writer
	Interactive bool
}

type session struct {
	streams Streams
	out     *ui.Printer
	errs    *ui.Printer
}

func Main(ctx context.Context, args []string, streams Streams) int {
	log := openRunLog(args)
	out := ui.New(streams.Out).Tee(log.writer())
	defer out.Close()
	errs := ui.New(streams.Err).Tee(log.writer())
	defer errs.Close()

	err := run(ctx, args, &session{streams: streams, out: out, errs: errs})
	out.Halt()
	if err == nil {
		log.discard()
		return 0
	}

	var incomplete *unfinished
	if errors.As(err, &incomplete) {
		log.discard()
		return int(incomplete.code)
	}

	var stopped *declined
	if errors.As(err, &stopped) {
		stopped.print(errs)
		log.discard()
		return int(refusal.CodeNotConfirmed)
	}

	code := refusal.ExitCode(err)
	report(errs, err)
	if code == int(refusal.CodeUsage) {
		log.discard()
		return code
	}
	if path := log.keep(err, code); path != "" {
		errs.Blank()
		errs.Paragraph("", "You can find logs to share with Zoorik support at "+path)
	}
	return code
}

func run(ctx context.Context, args []string, s *session) error {
	if len(args) == 0 {
		printUsage(s.streams.Out)
		return nil
	}

	switch args[0] {
	case "cluster":
		return runCluster(ctx, args[1:], s)
	case "vm":
		return runVM(ctx, args[1:], s)
	case "version", "--version", "-v":
		return runVersion(s.streams)
	case "help", "--help", "-h":
		printUsage(s.streams.Out)
		return nil
	default:
		printUsage(s.streams.Err)
		return usageError("zoorikctl", fmt.Sprintf("%q is not a zoorikctl command.", args[0]))
	}
}

func runCluster(ctx context.Context, args []string, s *session) error {
	if len(args) == 0 {
		printUsage(s.streams.Err)
		return usageError("zoorikctl", "`zoorikctl cluster` needs a verb: `prepare`, `connect`, "+
			"`grant-node-deletion` or `disconnect`.")
	}
	switch args[0] {
	case "connect":
		return runConnect(ctx, args[1:], s)
	case "disconnect":
		return runDisconnect(ctx, args[1:], s)
	case "prepare":
		return runPrepare(ctx, args[1:], s)
	case "grant-node-deletion":
		return runGrant(ctx, args[1:], s)
	default:
		printUsage(s.streams.Err)
		return usageError("zoorikctl", fmt.Sprintf("`zoorikctl cluster %s` is not a command. The verbs are "+
			"`prepare`, `connect`, `grant-node-deletion` and `disconnect`.", args[0]))
	}
}

type commonOptions struct {
	KubeContext string
	Kubeconfig  string
	DryRun      bool
	Yes         bool
}

func commonFlags(set *flag.FlagSet, common *commonOptions) {
	set.StringVar(&common.KubeContext, "kube-context", "", "the kubeconfig context to act on")
	set.StringVar(&common.KubeContext, "context", "", "the same as --kube-context")
	set.StringVar(&common.Kubeconfig, "kubeconfig", "", "kubeconfig file to read")
	set.BoolVar(&common.DryRun, "dry-run", false, "print the plan and exit")
	set.BoolVar(&common.Yes, "yes", false, "make the planned changes without asking")
	set.BoolVar(&common.Yes, "y", false, "the same as --yes")
}

func parseCommon(set *flag.FlagSet, args []string, out, errOut io.Writer, common *commonOptions) (bool, error) {
	set.SetOutput(errOut)
	set.Usage = func() {}
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(out)
			return false, nil
		}
		printUsage(errOut)
		return false, usageError(set.Name(), "That is not a flag zoorikctl understands.")
	}
	if set.NArg() > 0 {
		return false, usageError(set.Name(), fmt.Sprintf("`%s` takes no positional arguments, and was given %q.",
			set.Name(), set.Arg(0)))
	}
	common.KubeContext = strings.TrimSpace(common.KubeContext)
	return true, nil
}

func usageError(command, message string) error {
	return refusal.New(refusal.CodeUsage, message, "Run `"+command+" --help`.")
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, usageText)
}
