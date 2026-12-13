package cli

import (
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/daemon"
	"github.com/August-H/pearl-cli/internal/store"
)

// billingLabel names how a run is paid for. Jobs store the plain value.
func billingLabel(provider string) string {
	switch provider {
	case agent.ProviderChatGPT:
		return "ChatGPT subscription"
	case agent.ProviderClaude:
		return "Claude subscription"
	case agent.ProviderAntigravity:
		return "Gemini subscription"
	case daemon.BillingAPI:
		return "API"
	}
	return provider
}

// harnessLabel names a harness. Jobs store the plain value.
func harnessLabel(harness string) string {
	switch harness {
	case store.HarnessPearl:
		return "Pearl"
	case store.HarnessCodex:
		return "Codex"
	case store.HarnessClaude:
		return "Claude Code"
	case store.HarnessAntigravity:
		return "Antigravity"
	}
	return harness
}

// modelLabel is the name to show for a model: "Opus 5.5" rather than "opus". Each
// account names its own models, and the saved list has those names. Jobs store the
// plain ID, and commands such as `pearl model --set` take it.
func modelLabel(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if name := savedModelNames()[id]; name != "" {
		return name
	}
	return cachedReadableModelID(id)
}

var readableModelCache struct {
	sync.RWMutex
	names map[string]string
}

func cachedReadableModelID(id string) string {
	readableModelCache.RLock()
	name, ok := readableModelCache.names[id]
	readableModelCache.RUnlock()
	if ok {
		return name
	}
	name = readableModelID(id)
	readableModelCache.Lock()
	if readableModelCache.names == nil {
		readableModelCache.names = make(map[string]string, 32)
	}
	if len(readableModelCache.names) < 256 {
		readableModelCache.names[id] = name
	}
	readableModelCache.Unlock()
	return name
}

var (
	claudeModelID = regexp.MustCompile(`^claude-([a-z]+)-(\d+)(?:-(\d{1,2}))?(?:-\d{8})?(?:\[[^\]]*\])?$`)
	gptModelID    = regexp.MustCompile(`^gpt-(\d+(?:\.\d+)?)((?:-[a-z0-9]+)*)$`)
	geminiModelID = regexp.MustCompile(`^gemini-(\d+(?:\.\d+)?)((?:-[a-z0-9]+)*)$`)
)

// readableModelID covers full IDs that aren't in the saved list, such as the
// version a job reports it ran on. Anything else, like an alias with no known
// version, stays as it is.
func readableModelID(id string) string {
	if match := claudeModelID.FindStringSubmatch(id); match != nil {
		version := match[2]
		if match[3] != "" {
			version += "." + match[3]
		}
		return capitalized(match[1]) + " " + version
	}
	if match := gptModelID.FindStringSubmatch(id); match != nil {
		return "GPT-" + match[1] + modelNameWords(match[2])
	}
	if match := geminiModelID.FindStringSubmatch(id); match != nil {
		words := strings.TrimPrefix(match[2], "-")
		for _, level := range []struct{ suffix, label string }{
			{"xhigh", "XHigh"}, {"low", "Low"}, {"medium", "Medium"}, {"high", "High"},
		} {
			if base, found := strings.CutSuffix(words, "-"+level.suffix); found {
				return "Gemini " + match[1] + modelNameWords("-"+base) + " (" + level.label + ")"
			}
		}
		return "Gemini " + match[1] + modelNameWords(match[2])
	}
	return id
}

func modelNameWords(suffix string) string {
	var name strings.Builder
	for _, word := range strings.Split(strings.TrimPrefix(suffix, "-"), "-") {
		if word != "" {
			name.WriteString(" " + capitalized(word))
		}
	}
	return name.String()
}

func capitalized(word string) string {
	if word == "" {
		return ""
	}
	return strings.ToUpper(word[:1]) + word[1:]
}

const modelNamesStatTTL = time.Second

type modelNamesEnvKey struct {
	pearlConfigDir string
	home           string
	xdgConfigHome  string
	appData        string
	userProfile    string
}

func currentModelNamesEnvKey() modelNamesEnvKey {
	return modelNamesEnvKey{
		pearlConfigDir: os.Getenv("PEARL_CONFIG_DIR"),
		home:           os.Getenv("HOME"),
		xdgConfigHome:  os.Getenv("XDG_CONFIG_HOME"),
		appData:        os.Getenv("AppData"),
		userProfile:    os.Getenv("USERPROFILE"),
	}
}

var modelNames struct {
	sync.RWMutex
	envKey    modelNamesEnvKey
	checkedAt time.Time
	path      string
	modified  time.Time
	hasFile   bool
	names     map[string]string
}

func invalidateModelNamesCache() {
	modelNames.Lock()
	modelNames.checkedAt = time.Time{}
	modelNames.path = ""
	modelNames.modified = time.Time{}
	modelNames.hasFile = false
	modelNames.names = nil
	modelNames.Unlock()
}

// savedModelNames rereads the saved list only when it changes, because the
// dashboard asks for every job row on every frame.
func savedModelNames() map[string]string {
	envKey := currentModelNamesEnvKey()
	now := time.Now()
	modelNames.RLock()
	if modelNames.envKey == envKey && !modelNames.checkedAt.IsZero() && now.Sub(modelNames.checkedAt) < modelNamesStatTTL {
		names := modelNames.names
		modelNames.RUnlock()
		return names
	}
	modelNames.RUnlock()

	path, err := modelCatalogCachePath()
	if err != nil {
		return nil
	}
	info, err := os.Stat(path)
	modelNames.Lock()
	defer modelNames.Unlock()
	if err != nil {
		modelNames.envKey = envKey
		modelNames.checkedAt = now
		modelNames.path = path
		modelNames.modified = time.Time{}
		modelNames.hasFile = false
		modelNames.names = nil
		return nil
	}
	if modelNames.envKey == envKey && modelNames.hasFile && modelNames.path == path && modelNames.modified.Equal(info.ModTime()) {
		modelNames.checkedAt = now
		return modelNames.names
	}
	catalogs, _, _ := readSavedModelCatalogs()
	names := map[string]string{}
	for _, catalog := range catalogs {
		for _, model := range catalog.models {
			if model.Name != "" {
				names[model.ID] = model.Name
			}
		}
	}
	modelNames.envKey = envKey
	modelNames.checkedAt = now
	modelNames.path = path
	modelNames.modified = info.ModTime()
	modelNames.hasFile = true
	modelNames.names = names
	return names
}
