package main

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"

	"github.com/urfave/cli/v2"

	"github.com/cupogo/andvari/models/oid"

	"github.com/liut/morign/htdocs"
	"github.com/liut/morign/pkg/models/skills"
	svcagent "github.com/liut/morign/pkg/services/agent"
	"github.com/liut/morign/pkg/services/i18n"
	"github.com/liut/morign/pkg/services/llm"
	"github.com/liut/morign/pkg/services/stores"
	"github.com/liut/morign/pkg/services/tools"
	"github.com/liut/morign/pkg/settings"
	"github.com/liut/morign/pkg/web"
	webapi "github.com/liut/morign/pkg/web/api" // api 包 init() 注册路由；StartTurns 启动异步轮次 worker
)

const (
	ansiThink = "\033[2;3m"
	ansiReset = "\033[0m"
)

func usage(cc *cli.Context) error {
	return settings.Usage()
}

func initdb(cc *cli.Context) error {
	return stores.InitDB(cc.Context)
}

func importDocs(cc *cli.Context) error {
	input := cc.Args().First()
	file, err := os.Open(input)
	if err != nil {
		logger().Warn("open fail", "input", input, "err", err)
		return err
	}
	defer func() { _ = file.Close() }()
	difflog := cc.String("diff")
	var lw *os.File // log write dat
	if len(difflog) > 0 {
		lw, err = os.Create(difflog)
		if err != nil {
			logger().Warn("create fail", "difflog", difflog, "err", err)
			return err
		}
		defer func() { _ = lw.Close() }()
	} else {
		lw = os.Stderr
	}
	err = stores.Sgt().Corpus().ImportDocs(cc.Context, file, lw)
	if err != nil {
		logger().Warn("import fail", "input", input, "err", err)
		return err
	}
	return nil
}

// importSkillMD 导入单个 SKILL.md：归属与投放频道可指定，未指定归属时用上下文的登录用户。
func importSkillMD(cc *cli.Context) error {
	input := cc.Args().First()
	if input == "" {
		return fmt.Errorf("a SKILL.md path is required")
	}
	data, err := os.ReadFile(input)
	if err != nil {
		logger().Warn("read fail", "input", input, "err", err)
		return err
	}
	var opt stores.SkillImportOptions
	if s := cc.String("owner"); s != "" {
		u, uerr := stores.Sgt().Convo().GetUser(cc.Context, s)
		if uerr != nil {
			logger().Warn("resolve owner fail", "owner", s, "err", uerr)
			return fmt.Errorf("owner %q not found: %w", s, uerr)
		}
		opt.Owner = oid.Cast(u.GetOID())
	}
	if s := cc.String("channel"); s != "" {
		opt.Channel, err = skills.ParseChannels(s)
		if err != nil {
			logger().Warn("parse channel fail", "channel", s, "err", err)
			return err
		}
	}
	obj, err := stores.Sgt().Skill().ImportSkillMD(cc.Context, string(data), opt)
	if err != nil {
		logger().Warn("import skill fail", "input", input, "err", err)
		return fmt.Errorf("import %s: %w", input, err)
	}
	logger().Info("skill imported",
		"name", obj.Name, "id", obj.ID.String(),
		"owner", obj.Owner.String(), "channel", obj.Channel.String())
	return nil
}

func importSwagger(cc *cli.Context) error {
	input := cc.Args().First()
	if input == "" {
		return fmt.Errorf("input file or directory is required")
	}

	file, err := os.Open(input)
	if err != nil {
		logger().Warn("open fail", "input", input, "err", err)
		return err
	}
	defer func() { _ = file.Close() }()

	difflog := cc.String("diff")
	var lw *os.File
	if len(difflog) > 0 {
		lw, err = os.Create(difflog)
		if err != nil {
			logger().Warn("create fail", "difflog", difflog, "err", err)
			return err
		}
		defer func() { _ = lw.Close() }()
	} else {
		lw = os.Stderr
	}

	err = stores.Sgt().Capability().ImportCapabilities(cc.Context, file, lw, cc.String("mark-missing"))
	if err != nil {
		logger().Warn("import swagger fail", "input", input, "err", err)
		return err
	}
	return nil
}

func exportDocs(cc *cli.Context) error {
	output := cc.Args().First() // csv
	file, err := os.OpenFile(output, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		logger().Warn("open fail", "output", output, "err", err)
		return err
	}
	defer func() { _ = file.Close() }()
	ctx := context.Background()
	spec := &stores.CobDocumentSpec{}
	spec.Limit = 90
	spec.Sort = "id"
	ea := stores.ExportArg{
		Spec:   spec,
		Out:    file,
		Format: cc.String("format"),
	}
	return stores.Sgt().Corpus().ExportDocs(ctx, ea)
}

func cleanupMissed(cc *cli.Context) error {
	ctx := context.Background()
	prefix := cc.String("prefix")
	dryRun := cc.Bool("dry-run")
	lw := os.Stdout
	err := stores.Sgt().Capability().CleanupMissedCapabilities(ctx, lw, prefix, dryRun)
	if err != nil {
		logger().Warn("cleanup missed fail", "err", err)
		return err
	}
	return nil
}

func embeddingDocVector(cc *cli.Context) error {
	ctx := context.Background()
	target := cc.String("target")

	switch target {
	case "doc":
		spec := &stores.CobDocumentSpec{}
		spec.Limit = cc.Int("limit")
		spec.Sort = "id"
		return stores.Sgt().Corpus().SyncEmbeddingDocments(ctx, spec)
	case "mem":
		spec := &stores.ConvoMemorySpec{}
		spec.Limit = cc.Int("limit")
		spec.Sort = "id"
		return stores.Sgt().Convo().SyncEmbeddingMemories(ctx, spec)
	case "capability":
		spec := &stores.CapCapabilitySpec{}
		spec.Limit = cc.Int("limit")
		spec.Sort = "id"
		return stores.Sgt().Capability().SyncEmbeddingCapabilities(ctx, spec)
	default:
		return fmt.Errorf("unsupported target: %s (supported: doc, mem, capability)", target)
	}
}

func agent(cc *cli.Context) error {
	message := cc.String("message")
	stream := cc.Bool("stream")
	verbose := cc.Bool("verbose")
	interactive := cc.Bool("interactive")

	if !verbose {
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
	}

	if !interactive && message == "" {
		return fmt.Errorf("message is required, use -m flag")
	}

	if err := stores.InitDB(cc.Context); err != nil {
		return err
	}

	client, err := stores.NewLLMClient(&settings.Current.Interact)
	if err != nil {
		return err
	}

	preset, _ := stores.LoadPreset()
	toolreg := tools.NewRegistry(stores.Sgt(),
		tools.WithClientInfo(settings.Current.Name, settings.Version()),
	)
	toolreg.ApplyToolDescriptions(preset.Tools)

	if err := toolreg.LoadServers(cc.Context, stores.Sgt()); err != nil {
		logger().Warn("load MCP servers fail", "err", err)
	}

	toolExec := svcagent.NewToolExecutor(toolreg)
	loop := svcagent.NewAgentLoop(svcagent.AgentLoopConfig{
		LLM:      client,
		ToolExec: toolExec,
	}, svcagent.WithMaxLoop(settings.Current.MaxLoopIterations))

	if interactive {
		return runInteractive(cc.Context, loop, toolreg, preset.SystemPrompt, preset.ToolsPrompt, stream)
	}

	ctx := cc.Context
	sysMsg, tools := svcagent.BuildSystemMessage(ctx, toolreg, svcagent.SystemPromptParts{
		Base:  preset.SystemPrompt,
		Tools: preset.ToolsPrompt,
	})
	messages := []llm.Message{sysMsg, {Role: llm.RoleUser, Content: message}}

	if stream {
		cb := svcagent.StreamCallbacks{
			OnDelta: func(delta string) {
				fmt.Print(delta)
			},
			OnThink: func(think string) {
				fmt.Print(ansiThink + think + ansiReset)
			},
		}
		answer, err := svcagent.StreamChat(ctx, loop, messages, tools, cb)
		if err != nil {
			return fmt.Errorf("stream chat: %w", err)
		}
		_ = answer
		fmt.Println()
	} else {
		answer, err := loop.RunNonStreaming(ctx, messages, tools)
		if err != nil {
			return fmt.Errorf("chat: %w", err)
		}
		fmt.Println(answer)
	}

	return nil
}

func runInteractive(ctx context.Context, loop *svcagent.AgentLoop, toolreg *tools.Registry, sysPrompt, toolsPrompt string, stream bool) error {
	scanner := bufio.NewScanner(os.Stdin)
	sysMsg, tools := svcagent.BuildSystemMessage(ctx, toolreg, svcagent.SystemPromptParts{
		Base:  sysPrompt,
		Tools: toolsPrompt,
	})
	messages := []llm.Message{sysMsg}

	fmt.Println("Agent REPL. Type /exit to quit.")
	for {
		_, _ = fmt.Fprint(os.Stdout, "> ")
		if !scanner.Scan() {
			break
		}
		input := strings.TrimSpace(scanner.Text())
		if input == "" {
			continue
		}
		if input == "/exit" {
			break
		}

		messages = append(messages, llm.Message{Role: llm.RoleUser, Content: input})

		if stream {
			cb := svcagent.StreamCallbacks{
				OnDelta: func(delta string) {
					fmt.Print(delta)
				},
				OnThink: func(think string) {
					fmt.Print(ansiThink + think + ansiReset)
				},
			}
			answer, err := svcagent.StreamChat(ctx, loop, messages, tools, cb)
			if err != nil {
				fmt.Fprintf(os.Stderr, "\nerror: %v\n", err)
				continue
			}
			fmt.Println()
			if answer != "" {
				messages = append(messages, llm.Message{Role: llm.RoleAssistant, Content: answer})
			}
		} else {
			answer, err := loop.RunNonStreaming(ctx, messages, tools)
			if err != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
				continue
			}
			fmt.Println(answer)
			messages = append(messages, llm.Message{Role: llm.RoleAssistant, Content: answer})
		}
	}
	return scanner.Err()
}

func logger() *slog.Logger { return slog.Default() }

func main() {
	i18n.SetDefaultLang(settings.Current.I18nDefaultLang)

	if settings.InDevelop() {
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
			Level:     slog.LevelDebug,
			AddSource: true,
		})))
	} else {
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
			AddSource: true,
		})))
	}

	app := &cli.App{
		Usage:                  "A Backend for OpenAI/ChatGPT",
		UseShortOptionHandling: true,
		Commands: []*cli.Command{
			{
				Name:    "usage",
				Aliases: []string{"env"},
				Usage:   "show usage",
				Action:  usage,
			},
			{
				Name:   "initdb",
				Usage:  "init database schema",
				Action: initdb,
			},
			{
				Name:   "import",
				Usage:  "import documents from a csv",
				Action: importDocs,
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "diff", Aliases: []string{"diff-log"}, Value: "", Usage: "a filename of diff"},
				},
			},
			{
				Name:    "import-swagger",
				Usage:   "import API capabilities from swagger yaml/json",
				Aliases: []string{"import-capability"},
				Action:  importSwagger,
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "diff", Aliases: []string{"diff-log"}, Value: "", Usage: "a filename of diff"},
					&cli.StringFlag{Name: "mark-missing", Value: "", Usage: "mark capabilities whose endpoint matches prefix but not in imported file as missed"},
				},
			},
			{
				Name:   "import-skill",
				Usage:  "import a skill from a SKILL.md file",
				Action: importSkillMD,
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "owner", Value: "", Usage: "owner username or oid; resolved against the user table (required when there is no logged-in user)"},
					&cli.StringFlag{Name: "channel", Value: "", Usage: "publish to channels: web,wecom,feishu (default private)"},
				},
			},
			{
				Name:    "export",
				Usage:   "export documents to a csv",
				Aliases: []string{"exportDocs"},
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "format", Aliases: []string{"t"}, Value: "csv", Usage: "csv|jsonl"},
				},
				Action: exportDocs,
			},
			{
				Name:    "embedding",
				Usage:   "read prompt documents and embedding",
				Aliases: []string{"embedding-doc-vec"},
				Action:  embeddingDocVector,
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "target", Aliases: []string{"t"}, Value: "doc", Usage: "target to embed: doc|mem|capability"},
					&cli.IntFlag{Name: "limit", Aliases: []string{"l"}, Value: 90, Usage: "limit for query"},
				},
			},
			{
				Name:   "cleanup-missed",
				Usage:  "delete capabilities marked as missed",
				Action: cleanupMissed,
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "prefix", Value: "", Usage: "only cleanup capabilities with given endpoint prefix"},
					&cli.BoolFlag{Name: "dry-run", Value: false, Usage: "preview only, do not actually delete"},
				},
			},
			{
				Name:    "agent",
				Usage:   "test LLM agent",
				Aliases: []string{"llm", "chat"},
				Action:  agent,
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "message", Aliases: []string{"m"}, Usage: "message to send"},
					&cli.BoolFlag{Name: "stream", Aliases: []string{"s"}, Usage: "enable streaming response"},
					&cli.BoolFlag{Name: "verbose", Aliases: []string{"v"}, Usage: "show logs"},
					&cli.BoolFlag{Name: "interactive", Aliases: []string{"i"}, Usage: "interactive REPL mode"},
				},
			},
			{
				Name:    "web",
				Aliases: []string{"run"},
				Usage:   "run a web server",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "listen", Aliases: []string{"l"}, Value: settings.Current.HTTPListen, Usage: "http listen address"},
				},
				Action: webRun,
			},
			{
				Name: "version", Aliases: []string{"ver"},
				Usage: "show build version",
				Action: func(ctx *cli.Context) error {
					logger().Info("", "version", settings.Version(), "runtime", runtime.Version())
					return nil
				},
			},
		},
	}
	// if len(os.Args) < 2 {
	// 	webRun()
	// 	return
	// }
	if err := app.Run(os.Args); err != nil {
		logger().Error("app run fail", "err", err)
		os.Exit(1)
	}
}

func webRun(cc *cli.Context) error {
	if settings.InDevelop() {
		slog.SetLogLoggerLevel(slog.LevelDebug)
	}
	if err := stores.InitDB(cc.Context); err != nil {
		return err
	}

	srv := web.New(web.Config{
		Addr:       cc.String("listen"),
		Debug:      settings.InDevelop(),
		DocHandler: http.FileServer(http.FS(htdocs.FS())),
	})

	ctx := context.Background()
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go stores.NewImportWorker(stores.Sgt().Corpus()).Run(wctx)
	webapi.StartTurns(wctx)

	go func() {
		quit := make(chan os.Signal, 2)
		signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
		<-quit
		logger().Info("shuting down server...")
		cancel()
		if err := srv.Stop(ctx); err != nil {
			logger().Info("server shutdown:", "err", err)
		}
	}()

	return srv.Serve(ctx)
}
