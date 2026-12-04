package codex

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Ask the same CLI that runs turns, so its provider, profile, visibility rules,
// and bundled catalog determine the chooser instead of a potentially stale cache.
// This only requests metadata; it never starts a thread or a model turn.
func (a *Agent) loadModelsFromCLI(ctx context.Context) ([]core.ModelOption, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var native []nativeModel
	err := a.withMetadataAppServer(ctx, "cc-connect-model-list", func(stdin io.Writer, reader *bufio.Reader) error {
		var err error
		native, err = readNativeModelPages(stdin, reader, 2, false)
		return err
	})
	if err != nil {
		return nil, err
	}
	models := make([]core.ModelOption, 0, len(native))
	for _, model := range native {
		models = append(models, core.ModelOption{Name: model.Model, Desc: strings.TrimSpace(model.Description)})
	}
	return models, nil
}

func (a *Agent) withMetadataAppServer(ctx context.Context, clientName string, read func(io.Writer, *bufio.Reader) error) error {
	a.mu.RLock()
	command, workDir, codexHome := a.cmd, a.workDir, a.codexHome
	args := append([]string(nil), a.cliExtraArgs...)
	env := append([]string(nil), a.configEnv...)
	env = append(env, a.providerEnvLocked()...)
	env = append(env, a.sessionEnv...)
	provider, _, _, _ := a.activeProviderCodexConfig()
	var baseURL string
	if a.activeIdx >= 0 && a.activeIdx < len(a.providers) {
		baseURL = a.providers[a.activeIdx].BaseURL
	}
	a.mu.RUnlock()
	if provider != "" {
		args = append(args, "-c", fmt.Sprintf("model_provider=%q", provider))
	}
	if baseURL != "" {
		args = append(args, "-c", fmt.Sprintf("openai_base_url=%q", baseURL))
	}
	if codexHome != "" {
		env = append(env, "CODEX_HOME="+codexHome)
	}
	cmd, err := appServerProcess(ctx, a.sharedSSH, command, workDir, append(args, "app-server"), env)
	if err != nil {
		return fmt.Errorf("Codex metadata process: %w", err)
	}
	prepareCmdForKill(cmd)
	cmd.Cancel = func() error { return forceKillCmd(cmd) }
	cmd.WaitDelay = time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("Codex metadata stdin: %w", err)
	}
	defer func() { _ = stdin.Close() }()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("Codex metadata stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("Codex metadata start app-server: %w", err)
	}
	defer func() {
		_ = forceKillCmd(cmd)
		_ = cmd.Wait()
	}()
	stopClose := context.AfterFunc(ctx, func() { _ = stdout.Close() })
	defer stopClose()
	reader := bufio.NewReader(stdout)
	if err := rpcRequestOverIO(stdin, reader, 1, "initialize", map[string]any{
		"clientInfo": map[string]any{
			"name": clientName, "version": "0.1.0",
		},
	}, nil); err != nil {
		return err
	}
	if err := rpcNotifyOverIO(stdin, "initialized", map[string]any{}); err != nil {
		return err
	}
	return read(stdin, reader)
}

type nativeModel struct {
	Model         string `json:"model"`
	ID            string `json:"id"`
	Description   string `json:"description"`
	Hidden        bool   `json:"hidden"`
	IsDefault     bool   `json:"isDefault"`
	DefaultEffort string `json:"defaultReasoningEffort"`
	Supported     []struct {
		Effort string `json:"reasoningEffort"`
	} `json:"supportedReasoningEfforts"`
}

func readNativeModelPages(stdin io.Writer, reader *bufio.Reader, firstID int64, includeHidden bool) ([]nativeModel, error) {
	var models []nativeModel
	seenModels, seenCursors := map[string]bool{}, map[string]bool{}
	cursor := ""
	for id := firstID; ; id++ {
		params := map[string]any{"includeHidden": includeHidden}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page struct {
			Data       []nativeModel `json:"data"`
			NextCursor *string       `json:"nextCursor"`
		}
		if err := rpcRequestOverIO(stdin, reader, id, "model/list", params, &page); err != nil {
			return nil, err
		}
		for _, model := range page.Data {
			name := strings.TrimSpace(model.Model)
			if name == "" {
				name = strings.TrimSpace(model.ID)
			}
			if name == "" || (model.Hidden && !includeHidden) || seenModels[name] {
				continue
			}
			seenModels[name] = true
			model.Model = name
			models = append(models, model)
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			return models, nil
		}
		cursor = *page.NextCursor
		if seenCursors[cursor] {
			return nil, fmt.Errorf("model list repeated pagination cursor")
		}
		seenCursors[cursor] = true
	}
}

func (a *Agent) SharedChatReasoning(ctx context.Context, model string) (core.SharedReasoningOptions, error) {
	if model == "" {
		model = a.GetModel()
	}
	effort := a.GetReasoningEffort()
	var options core.SharedReasoningOptions
	err := a.withMetadataAppServer(ctx, "cc-connect-shared-reasoning", func(stdin io.Writer, reader *bufio.Reader) error {
		if model == "" || effort == "" {
			var runtime struct {
				Config struct {
					Model  string `json:"model"`
					Effort string `json:"model_reasoning_effort"`
				} `json:"config"`
			}
			if err := rpcRequestOverIO(stdin, reader, 2, "config/read", map[string]any{"includeLayers": false}, &runtime); err != nil {
				return err
			}
			if model == "" {
				model = strings.TrimSpace(runtime.Config.Model)
			}
			if effort == "" {
				effort = normalizeRuntimeReasoningEffort(runtime.Config.Effort)
			}
		}
		models, err := readNativeModelPages(stdin, reader, 3, model != "")
		if err != nil {
			return err
		}
		for _, entry := range models {
			if model != "" && !strings.EqualFold(entry.Model, model) && !strings.EqualFold(entry.ID, model) {
				continue
			}
			if model == "" && (!entry.IsDefault || entry.Hidden) {
				continue
			}
			options = core.SharedReasoningOptions{Model: entry.Model, Default: normalizeRuntimeReasoningEffort(entry.DefaultEffort)}
			for _, choice := range entry.Supported {
				value := normalizeRuntimeReasoningEffort(choice.Effort)
				if value != "" && !slices.Contains(options.Efforts, value) {
					options.Efforts = append(options.Efforts, value)
				}
			}
			if slices.Contains(options.Efforts, effort) {
				options.Default = effort
			}
			return nil
		}
		return fmt.Errorf("Codex model catalog has no entry for the selected model")
	})
	return options, err
}
