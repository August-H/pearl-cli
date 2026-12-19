package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/daemon"
	"golang.org/x/term"
)

const modelUsage = "Usage: pearl model [--list] [--search <query> | --set <model-id>] [--refresh]"

func runModel(args []string) int {
	var (
		list    bool
		search  string
		refresh bool
		setFlag bool
		setID   string
	)
	rest := make([]string, 0, len(args))
	for index := 0; index < len(args); index++ {
		argument := args[index]
		name, value, hasValue := strings.Cut(argument, "=")
		switch name {
		case "--list":
			list = true
		case "--search":
			if !hasValue && index+1 < len(args) && !strings.HasPrefix(args[index+1], "-") {
				index++
				value = args[index]
			}
			search = strings.TrimSpace(value)
			if search == "" {
				fmt.Fprintln(os.Stderr, "--search requires a non-empty query")
				fmt.Fprintln(os.Stderr, modelUsage)
				return 2
			}
			list = true
		case "--refresh":
			refresh = true
		case "--update-cache":
			// Not for people: this is how the picker checks in the background.
			return updateModelCatalogCache()
		case "--set":
			setFlag = true
			if hasValue {
				setID = value
			} else if index+1 < len(args) {
				index++
				setID = args[index]
			} else {
				fmt.Fprintln(os.Stderr, "--set requires a model ID")
				fmt.Fprintln(os.Stderr, modelUsage)
				return 2
			}
		case "-h", "--help":
			fmt.Println(modelUsage)
			fmt.Println("  no flags    Open the interactive model picker")
			fmt.Println("  --list      Print the grouped model list")
			fmt.Println("  --search Q  List models matching every word in the name or ID (case-insensitive)")
			fmt.Println("  --set ID    Set the model directly")
			fmt.Println("  --refresh   Wait for an up-to-date list instead of using the saved one")
			fmt.Println(`Example: pearl model --search "flash high"`)
			return 0
		default:
			rest = append(rest, argument)
		}
	}
	if len(rest) != 0 {
		first := rest[0]
		switch {
		case strings.HasPrefix(first, "-"):
			fmt.Fprintf(os.Stderr, "unknown flag %q\n", first)
		case len(rest) == 1 && !list && !setFlag:
			suggested := first
			if strings.ContainsAny(first, " \t") {
				suggested = fmt.Sprintf("%q", first)
			}
			fmt.Fprintf(os.Stderr, "unexpected argument %q; did you mean: pearl model --set %s\n", first, suggested)
		default:
			fmt.Fprintf(os.Stderr, "unexpected argument %q\n", first)
		}
		fmt.Fprintln(os.Stderr, modelUsage)
		return 2
	}

	if setFlag {
		if search != "" {
			fmt.Fprintln(os.Stderr, "--search cannot be used with --set")
			return 2
		}
		if strings.TrimSpace(setID) == "" {
			fmt.Fprintln(os.Stderr, "Model ID cannot be empty")
			return 2
		}
		return setModel(strings.TrimSpace(setID))
	}

	currentID := currentModelID()
	if list || !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return listModels(currentID, refresh, search)
	}
	return pickModel(currentID, refresh)
}

func currentModelID() string {
	settings, err := agent.LoadAgentSettings()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(agent.AgentModel(settings))
}

func currentProvider() string {
	settings, _ := agent.LoadAgentSettings()
	return agent.AgentProvider(settings)
}

// setModel selects a model by ID from a signed-in connection and selects that
// connection.
func setModel(id string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Only wait for a new list if the saved one doesn't have this model.
	var rows []modelRow
	if catalogs, _, ok := readSavedModelCatalogs(); ok {
		rows = connectedModelRows(catalogs, currentProvider(), id)
	}
	known := modelRowsInclude(rows, id)
	var refreshed []modelCatalog
	if !known {
		refreshed = refreshModelCatalogs(ctx)
		rows = connectedModelRows(refreshed, currentProvider(), id)
		known = modelRowsInclude(rows, id)
	}
	if !known {
		base := fmt.Sprintf("model %q isn't offered by your signed-in accounts", id)
		if notice := modelCatalogNotice(refreshed); notice != "" {
			base += fmt.Sprintf(" (%s)", notice)
		}
		if suggestions := suggestModelMatches(rows, id, 3); len(suggestions) > 0 {
			formatted := make([]string, len(suggestions))
			for index, match := range suggestions {
				formatted[index] = formatModelSuggestion(match)
			}
			return printError("Model", fmt.Errorf("%s; did you mean %s? Run `pearl model --list`", base, strings.Join(formatted, ", ")))
		}
		return printError("Model", fmt.Errorf("%s; run `pearl model --list`", base))
	}
	settingsPath, err := saveModelChoice(rows, id)
	if err != nil {
		return printError("Model", err)
	}
	fmt.Println("Model:", modelLabel(id))
	fmt.Println("Saved to", settingsPath)
	return 0
}

func modelRowsInclude(rows []modelRow, id string) bool {
	for _, row := range rows {
		if row.kind == modelRowOption && row.id == id {
			return true
		}
	}
	return false
}

type scoredModelMatch struct {
	row      modelRow
	rank     int
	distance int
}

// suggestModelMatches finds the closest available models matching a mistyped ID
// or display name, returning up to limit deduplicated rows.
func suggestModelMatches(rows []modelRow, query string, limit int) []modelRow {
	normalized := strings.ToLower(strings.TrimSpace(query))
	if normalized == "" || limit <= 0 {
		return nil
	}
	tokens := strings.Fields(normalized)
	queryLen := len([]rune(normalized))
	maxDist := min(3, max(1, queryLen/3))

	bestByID := make(map[string]scoredModelMatch)
	for _, row := range rows {
		if row.kind != modelRowOption || strings.TrimSpace(row.id) == "" {
			continue
		}
		idLower := strings.ToLower(row.id)
		nameLower := strings.ToLower(strings.TrimSpace(row.name))
		shortLower := strings.ToLower(modelDisplayName(row.id, row.name))

		idDist := editDistance(normalized, idLower)
		dist := idDist
		if shortLower != "" {
			dist = min(dist, editDistance(normalized, shortLower))
		}
		if nameLower != "" {
			dist = min(dist, editDistance(normalized, nameLower))
		}

		rank := -1
		switch {
		case idLower == normalized || (nameLower != "" && nameLower == normalized) || (shortLower != "" && shortLower == normalized):
			rank = 0
		case strings.HasPrefix(idLower, normalized) ||
			(shortLower != "" && strings.HasPrefix(shortLower, normalized)) ||
			(nameLower != "" && strings.HasPrefix(nameLower, normalized)):
			rank = 1
		case strings.Contains(idLower, normalized) ||
			(nameLower != "" && strings.Contains(nameLower, normalized)) ||
			modelMatchesTokens(row, tokens) ||
			(len([]rune(idLower)) >= 3 && strings.Contains(normalized, idLower)):
			rank = 2
		default:
			candidateMin := len([]rune(idLower))
			if shortLower != "" && editDistance(normalized, shortLower) == dist {
				candidateMin = len([]rune(shortLower))
			} else if nameLower != "" && editDistance(normalized, nameLower) == dist {
				candidateMin = len([]rune(nameLower))
			}
			if dist <= maxDist && dist < queryLen && dist <= max(1, candidateMin/2) {
				rank = 3
			}
		}
		if rank < 0 {
			continue
		}
		candidate := scoredModelMatch{row: row, rank: rank, distance: dist}
		if existing, found := bestByID[row.id]; !found ||
			candidate.rank < existing.rank ||
			(candidate.rank == existing.rank && candidate.distance < existing.distance) {
			bestByID[row.id] = candidate
		}
	}
	if len(bestByID) == 0 {
		return nil
	}
	scored := make([]scoredModelMatch, 0, len(bestByID))
	for _, match := range bestByID {
		scored = append(scored, match)
	}
	sort.Slice(scored, func(left, right int) bool {
		if scored[left].rank != scored[right].rank {
			return scored[left].rank < scored[right].rank
		}
		if scored[left].distance != scored[right].distance {
			return scored[left].distance < scored[right].distance
		}
		return scored[left].row.id < scored[right].row.id
	})
	if len(scored) > limit {
		scored = scored[:limit]
	}
	matches := make([]modelRow, len(scored))
	for index, match := range scored {
		matches[index] = match.row
	}
	return matches
}

func formatModelSuggestion(row modelRow) string {
	if short := modelDisplayName(row.id, row.name); short != "" {
		return fmt.Sprintf("%q (%s)", row.id, short)
	}
	return fmt.Sprintf("%q", row.id)
}

func editDistance(left, right string) int {
	a, b := []rune(left), []rune(right)
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	prevPrev := make([]int, len(b)+1)
	previous := make([]int, len(b)+1)
	current := make([]int, len(b)+1)
	for j := range previous {
		previous[j] = j
	}
	for i := 1; i <= len(a); i++ {
		current[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			best := min(
				previous[j]+1,
				min(current[j-1]+1, previous[j-1]+cost),
			)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				best = min(best, prevPrev[j-2]+1)
			}
			current[j] = best
		}
		prevPrev, previous, current = previous, current, prevPrev
	}
	return previous[len(b)]
}

// saveModelChoice saves a chosen model. The harness follows from its provider.
func saveModelChoice(rows []modelRow, id string) (string, error) {
	for _, row := range rows {
		if row.kind == modelRowOption && row.id == id && row.connection != "" {
			return agent.ConfigureProviderModel(row.connection, id)
		}
	}
	return agent.ConfigureAgentModel(id)
}

// modelCatalog is what one sign-in offers.
type modelCatalog struct {
	lab       string
	provider  string
	login     string
	connected bool
	models    []daemon.AgentModel
	stale     bool
	err       error
}

// loadModelCatalogs asks every connection for its models at once, so it takes as
// long as the slowest one.
var loadModelCatalogs = func(ctx context.Context) []modelCatalog {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	catalogs := []modelCatalog{
		{lab: "anthropic", provider: agent.ProviderClaude, login: "claude"},
		{lab: "openai", provider: agent.ProviderChatGPT, login: "chatgpt"},
		{lab: "google", provider: agent.ProviderAntigravity, login: "antigravity"},
	}
	load := map[string]func(*modelCatalog){
		agent.ProviderClaude: func(catalog *modelCatalog) {
			installed, signedIn, err := daemon.ClaudeSignInState(ctx)
			if !installed {
				return
			}
			if err != nil {
				catalog.connected = true
				catalog.err = err
				return
			}
			if catalog.connected = signedIn; catalog.connected {
				catalog.models, catalog.err = daemon.ClaudeModels(ctx)
			}
		},
		agent.ProviderChatGPT: func(catalog *modelCatalog) {
			*catalog = loadChatGPTCatalog(ctx)
		},
		agent.ProviderAntigravity: func(catalog *modelCatalog) {
			if _, err := daemon.FindAntigravity(); err == nil && daemon.AntigravitySignedIn() {
				catalog.connected = true
				catalog.models, catalog.err = daemon.AntigravityModels(ctx)
			}
		},
	}
	var wait sync.WaitGroup
	for index := range catalogs {
		wait.Add(1)
		go func(catalog *modelCatalog) {
			defer wait.Done()
			load[catalog.provider](catalog)
		}(&catalogs[index])
	}
	wait.Wait()
	return catalogs
}

func loadChatGPTCatalog(ctx context.Context) modelCatalog {
	catalog := modelCatalog{lab: "openai", provider: agent.ProviderChatGPT, login: "chatgpt"}
	client := newChatGPTClient()
	accounts, err := client.Accounts(ctx)
	if err != nil {
		catalog.err = err
		return catalog
	}
	for _, account := range accounts {
		catalog.connected = catalog.connected || account.Active && account.Connected
	}
	if catalog.connected {
		models, err := client.Models(ctx)
		catalog.err = err
		for _, model := range models {
			name := model.Name
			if name == "" {
				name = readableModelID(model.ID)
			}
			catalog.models = append(catalog.models, daemon.AgentModel{ID: model.ID, Name: name})
		}
	}
	return catalog
}

// connectedModelRows lists the models from every signed-in connection, by lab.
func connectedModelRows(catalogs []modelCatalog, provider, currentID string) []modelRow {
	var rows []modelRow
	for _, catalog := range catalogs {
		if len(catalog.models) == 0 {
			continue
		}
		rows = append(rows, modelRow{kind: modelRowHeader, provider: catalog.lab})
		for _, model := range catalog.models {
			rows = append(rows, modelRow{
				kind: modelRowOption, provider: catalog.lab, connection: catalog.provider,
				id: model.ID, name: model.Name,
				current: catalog.provider == provider && model.ID == currentID,
			})
		}
	}
	return rows
}

// modelCatalogNotice says what's missing from the list and why.
func modelCatalogNotice(catalogs []modelCatalog) string {
	hasModels := false
	var parts, logins []string
	for _, catalog := range catalogs {
		if len(catalog.models) > 0 {
			hasModels = true
		}
		if catalog.err != nil {
			parts = append(parts, "Couldn't load "+modelLabDisplayName(catalog.lab)+" models: "+dashboardText(catalog.err.Error()))
		} else if !catalog.connected {
			logins = append(logins, catalog.login)
		}
	}
	if len(logins) > 0 {
		prefix := "Sign in to see models: pearl auth login "
		if hasModels {
			prefix = "Sign in for more models: pearl auth login "
		}
		parts = append(parts, prefix+strings.Join(logins, "|"))
	}
	return strings.Join(parts, " · ")
}

// modelChoices returns what `pearl model` offers: the models of every signed-in
// connection.
func modelChoices(ctx context.Context, currentID string, refresh bool) ([]modelRow, string, error) {
	catalogs := currentModelCatalogs(ctx, refresh)
	provider := currentProvider()
	if rows := connectedModelRows(catalogs, provider, currentID); len(rows) > 0 {
		return rows, modelCatalogNotice(catalogs), nil
	}
	if notice := modelCatalogNotice(catalogs); notice != "" {
		return nil, "", errors.New(notice)
	}
	return nil, "", errors.New("no models are available from your signed-in accounts")
}

func listModels(currentID string, refresh bool, search string) int {
	rows, notice, err := modelChoices(context.Background(), currentID, refresh)
	if err != nil {
		return printError("Model", err)
	}
	rows = filterModelRows(rows, search)
	if len(rows) == 0 {
		if notice != "" {
			fmt.Fprintln(os.Stderr, notice)
		}
		return printError("Model", fmt.Errorf("no models match %q. Run `pearl model --list` to see all models", search))
	}
	if currentID != "" && (search == "" || modelRowsInclude(rows, currentID)) {
		fmt.Println("Current:", currentID)
	}
	color := os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" &&
		term.IsTerminal(int(os.Stdout.Fd()))
	writeGroupedModels(os.Stdout, rows, color)
	if notice != "" {
		fmt.Fprintln(os.Stderr, notice)
	}
	return 0
}

func writeGroupedModels(output io.Writer, rows []modelRow, color bool) {
	for _, lab := range buildModelLabRows(rows) {
		fmt.Fprintln(output)
		fmt.Fprintln(output, dashboardPaint(color, ansiBold+ansiCyan, modelLabTitle(lab)))
		var labRows []modelRow
		maxIDWidth := 0
		for _, row := range rows {
			if row.kind == modelRowOption && row.provider == lab.provider {
				labRows = append(labRows, row)
				maxIDWidth = max(maxIDWidth, len([]rune(row.id))+2)
			}
		}
		for _, row := range labRows {
			writeModelLine(output, row, maxIDWidth, color)
		}
	}
}

func writeModelLine(output io.Writer, row modelRow, idWidth int, color bool) {
	marker := "  "
	if row.current {
		marker = "* "
	}
	idColumn := marker + row.id
	var details []string
	if short := modelDisplayName(row.id, row.name); short != "" {
		details = append(details, short)
	}
	if row.context != "" {
		details = append(details, "("+row.context+" ctx)")
	}
	detailColumn := strings.Join(details, "  ")
	if detailColumn == "" {
		if row.current {
			fmt.Fprintln(output, dashboardPaint(color, ansiGreen, idColumn))
			return
		}
		fmt.Fprintln(output, idColumn)
		return
	}
	padding := strings.Repeat(" ", max(2, idWidth-len([]rune(idColumn))+2))
	if row.current {
		fmt.Fprintln(output, dashboardPaint(color, ansiGreen, idColumn+padding+detailColumn))
		return
	}
	fmt.Fprintln(output, idColumn+padding+dashboardPaint(color, ansiDim, detailColumn))
}

func modelDisplayName(id, name string) string {
	name = strings.TrimSpace(name)
	if name == "" || strings.EqualFold(name, id) {
		return ""
	}
	if provider, _, found := strings.Cut(id, "/"); found && strings.HasPrefix(name, provider+": ") {
		name = strings.TrimPrefix(name, provider+": ")
	}
	return name
}

func pickModel(currentID string, refresh bool) int {
	picker, err := loadModelPickerWithFeedback(
		context.Background(),
		os.Stderr,
		term.IsTerminal(int(os.Stderr.Fd())) && os.Getenv("TERM") != "dumb",
		currentID,
		refresh,
	)
	if err != nil {
		return printError("Model", err)
	}
	chosen, err := runModelTUI(os.Stdin, os.Stdout, picker.rows, currentID, picker.notice)
	if err != nil {
		return printError("Model", err)
	}
	if chosen == "" {
		fmt.Println("Model unchanged:", displayCurrentModel(currentID))
		return 0
	}
	settingsPath, err := saveModelChoice(picker.rows, chosen)
	if err != nil {
		return printError("Model", err)
	}
	fmt.Println("Model:", modelLabel(chosen))
	fmt.Println("Saved to", settingsPath)
	return 0
}

func loadModelPickerWithFeedback(
	ctx context.Context,
	stderr io.Writer,
	isTTY bool,
	currentID string,
	refresh bool,
) (*modelPickerState, error) {
	showLoading := refresh
	if !showLoading {
		_, _, ok := readSavedModelCatalogs()
		showLoading = !ok
	}
	if showLoading {
		fmt.Fprint(stderr, "Loading models...")
	}
	picker, err := loadModelPicker(ctx, currentID, refresh)
	if showLoading {
		if isTTY {
			fmt.Fprint(stderr, "\r\x1b[2K")
		} else {
			fmt.Fprintln(stderr)
		}
	}
	return picker, err
}

func loadModelPicker(ctx context.Context, currentID string, refresh bool) (*modelPickerState, error) {
	rows, notice, err := modelChoices(ctx, currentID, refresh)
	if err != nil {
		return nil, err
	}
	return newModelPickerState(rows, currentID, notice), nil
}

func dashboardModelPickerCommand(arguments []string) (interactive, refresh bool) {
	for _, argument := range arguments {
		if argument != "--refresh" {
			return false, false
		}
		refresh = true
	}
	return true, refresh
}

func displayCurrentModel(currentID string) string {
	if currentID == "" {
		return "(unset)"
	}
	return modelLabel(currentID)
}
