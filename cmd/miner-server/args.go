package main

import (
	"flag"
	"fmt"
	"io"
	"strings"

	"twitchdropsminergo/internal/i18n"
	"twitchdropsminergo/internal/runtime"
)

type cliOptions struct {
	RuntimeDir  string
	Healthcheck bool
	Login       bool
}

func newFlagSet(options *cliOptions) *flag.FlagSet {
	flagSet := flag.NewFlagSet("miner-server", flag.ContinueOnError)
	flagSet.SetOutput(io.Discard)
	flagSet.StringVar(&options.RuntimeDir, "runtime-dir", runtime.DefaultRootDir, i18n.T("cli.flag_runtime_dir", "default", runtime.DefaultRootDir))
	flagSet.BoolVar(&options.Login, "login", false, i18n.T("cli.flag_login"))
	flagSet.BoolVar(&options.Healthcheck, "healthcheck", false, i18n.T("cli.flag_healthcheck"))
	return flagSet
}

// parseArgs 解析命令行参数，请求帮助时返回 flag.ErrHelp
func parseArgs(args []string) (cliOptions, error) {
	var options cliOptions
	flagSet := newFlagSet(&options)
	if err := flagSet.Parse(args); err != nil {
		return cliOptions{}, err
	}

	if flagSet.NArg() > 0 {
		return cliOptions{}, i18n.Error("cli.unsupported_positional_arguments", "arguments", strings.Join(flagSet.Args(), " "))
	}
	if options.Healthcheck && options.Login {
		return cliOptions{}, i18n.Error("cli.healthcheck_and_login_conflict")
	}

	return options, nil
}

// usageText 自行排版，flag 包的 PrintDefaults 带有固定的英文
func usageText() string {
	var text strings.Builder
	fmt.Fprintln(&text, i18n.T("cli.usage"))
	newFlagSet(&cliOptions{}).VisitAll(func(option *flag.Flag) {
		fmt.Fprintf(&text, "  -%-12s %s\n", option.Name, option.Usage)
	})
	return text.String()
}
