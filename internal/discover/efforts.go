package discover

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
)

// standardEffortOrder is the canonical lowest-to-highest ordering of active
// reasoning effort levels. "none" and "off" are intentionally omitted per
// owner preference so the effort picker only offers active levels.
var standardEffortOrder = []string{"minimal", "low", "medium", "high", "xhigh", "max", "ultra"}

// fallbackEffortLevels are the active effort levels offered when a service
// reports that a model supports reasoning effort, gives no per-model list,
// and no matching model is found in the live public catalog.
var fallbackEffortLevels = []string{"low", "medium", "high", "max"}

const (
	// FallbackDefaultEffort is the default effort paired with
	// fallbackEffortLevels.
	FallbackDefaultEffort = "medium"

	// LiveEffortVendorOrcaRouter indexes OrcaRouter's own catalog entries.
	LiveEffortVendorOrcaRouter = "orcarouter"
	// LiveEffortVendorTrustedRouter indexes TrustedRouter's own catalog entries.
	LiveEffortVendorTrustedRouter = "trustedrouter"
	// LiveEffortVendorObscurify indexes Obscurify's own catalog entries.
	LiveEffortVendorObscurify = "obscurify"

	liveEffortsTTL     = 24 * time.Hour
	liveEffortsRetry   = 10 * time.Minute
	liveEffortsTimeout = 30 * time.Second
)

// FallbackEffortLevels returns a copy of the backup effort list for reasoning
// models whose service gives no per-model list and has no public catalog match.
func FallbackEffortLevels() []string {
	return slices.Clone(fallbackEffortLevels)
}

// NormalizeEffortLevels filters raw effort names to active levels in canonical
// lowest-to-highest order (omitting "none"/"off") and chooses the default:
// defaultEffort when present, lowest level when defaultEffort was "none"/"off",
// else "medium", else "high", else the lowest level.
func NormalizeEffortLevels(raw []string, defaultEffort string) ([]string, string) {
	if len(raw) == 0 {
		return nil, ""
	}
	seen := make(map[string]bool, len(raw))
	for _, value := range raw {
		v := strings.ToLower(strings.TrimSpace(value))
		if v == "" || v == "none" || v == "off" {
			continue
		}
		seen[v] = true
	}
	if len(seen) == 0 {
		return nil, ""
	}
	levels := make([]string, 0, len(seen))
	for _, known := range standardEffortOrder {
		if seen[known] {
			levels = append(levels, known)
			delete(seen, known)
		}
	}
	if len(seen) > 0 {
		extra := make([]string, 0, len(seen))
		for v := range seen {
			extra = append(extra, v)
		}
		slices.Sort(extra)
		levels = append(levels, extra...)
	}
	def := strings.ToLower(strings.TrimSpace(defaultEffort))
	switch {
	case slices.Contains(levels, def):
		return levels, def
	case def == "none" || def == "off":
		return levels, levels[0]
	case slices.Contains(levels, "medium"):
		return levels, "medium"
	case slices.Contains(levels, "high"):
		return levels, "high"
	default:
		return levels, levels[0]
	}
}

// LiveEffort is the dynamic reasoning effort metadata for one model.
type LiveEffort struct {
	Levels  []string `json:"levels,omitempty"`
	Default string   `json:"default,omitempty"`
	// Thinking reports that the provider advertised reasoning or thinking
	// support for the model even though it did not list specific effort levels.
	Thinking bool `json:"thinking,omitempty"`
	// ExplicitNone reports that the provider explicitly declared no effort
	// levels (such as TrustedRouter's empty capabilities.reasoning_effort, or
	// a non-thinking sibling in Obscurify).
	ExplicitNone bool `json:"explicit_none,omitempty"`
}

// LiveEffortEntry is one reasoning model from OpenRouter's public catalog.
type LiveEffortEntry struct {
	ID      string   `json:"id"`
	Name    string   `json:"name,omitempty"`
	Levels  []string `json:"levels,omitempty"`
	Default string   `json:"default,omitempty"`
	// Wildcard marks OpenRouter entries whose supported_efforts was null
	// (meaning OpenRouter's own gateway accepts all 6 levels by translating
	// them to token budgets, not that the underlying model natively supports
	// those levels on other services). Wildcard entries match OpenRouter exact
	// lookups only and are excluded from cross-provider lookups.
	Wildcard bool `json:"wildcard,omitempty"`
}

// LiveEffortCatalog holds the last live read of model effort levels from
// OpenRouter's public model list and configured router public catalogs.
type LiveEffortCatalog struct {
	Updated           time.Time                        `json:"updated"`
	OpenRouterUpdated time.Time                        `json:"openrouter_updated,omitempty"`
	ProviderUpdated   map[string]time.Time             `json:"provider_updated,omitempty"`
	OpenRouter        []LiveEffortEntry                `json:"openrouter,omitempty"`
	Provider          map[string]map[string]LiveEffort `json:"provider,omitempty"`
}

// LiveEffortIndex indexes LiveEffortEntry records for deterministic matching
// across providers by exact ID, vendor + bare ID, bare ID, cleaned display
// name, and date-stripped consensus.
type LiveEffortIndex struct {
	byFullID           map[string]LiveEffort
	byVendorBare       map[string]LiveEffort
	byVendorDateStrip  map[string][]LiveEffort
	byBareID           map[string][]LiveEffort
	byCleanName        map[string][]LiveEffort
	byDateStrippedBare map[string][]LiveEffort
	byDateStrippedName map[string][]LiveEffort
}

// BuildEffortIndex builds a lookup index from OpenRouter-shaped entries.
// Wildcard entries are indexed in byFullID (for OpenRouter itself) only, never
// in the cross-provider tables.
func BuildEffortIndex(entries []LiveEffortEntry) *LiveEffortIndex {
	if len(entries) == 0 {
		return nil
	}
	idx := &LiveEffortIndex{
		byFullID:           make(map[string]LiveEffort, len(entries)),
		byVendorBare:       make(map[string]LiveEffort, len(entries)),
		byVendorDateStrip:  make(map[string][]LiveEffort, len(entries)),
		byBareID:           make(map[string][]LiveEffort, len(entries)),
		byCleanName:        make(map[string][]LiveEffort, len(entries)*2),
		byDateStrippedBare: make(map[string][]LiveEffort, len(entries)),
		byDateStrippedName: make(map[string][]LiveEffort, len(entries)*2),
	}
	for _, entry := range entries {
		levels, def := NormalizeEffortLevels(entry.Levels, entry.Default)
		if len(levels) == 0 || entry.ID == "" {
			continue
		}
		eff := LiveEffort{Levels: levels, Default: def, Thinking: true}
		fullID := strings.ToLower(strings.TrimSpace(entry.ID))
		if _, exists := idx.byFullID[fullID]; !exists {
			idx.byFullID[fullID] = eff
		}
		// Never use OpenRouter wildcard (supported_efforts: null) or tagged
		// variants (:free, :thinking, :exacto) for cross-provider lookups.
		if entry.Wildcard || strings.Contains(fullID, ":") {
			continue
		}
		vendor, bare, hasVendor := strings.Cut(fullID, "/")
		if !hasVendor {
			bare = fullID
			vendor = ""
		}
		bareKey := normalizeModelKey(bare)
		if bareKey != "" {
			if vendor != "" {
				vk := canonicalVendor(vendor) + "/" + bareKey
				if _, exists := idx.byVendorBare[vk]; !exists {
					idx.byVendorBare[vk] = eff
				}
				if stripped := stripDateSuffix(bareKey); stripped != "" && stripped != bareKey {
					vdk := canonicalVendor(vendor) + "/" + stripped
					idx.byVendorDateStrip[vdk] = append(idx.byVendorDateStrip[vdk], eff)
				}
			}
			idx.byBareID[bareKey] = append(idx.byBareID[bareKey], eff)
			if stripped := stripDateSuffix(bareKey); stripped != "" && stripped != bareKey {
				idx.byDateStrippedBare[stripped] = append(idx.byDateStrippedBare[stripped], eff)
			}
		}
		nameKeys := make(map[string]bool, 3)
		if entry.Name != "" {
			if k := normalizeModelKey(OpenRouterModelName(entry.Name)); k != "" {
				nameKeys[k] = true
			}
		}
		if bareKey != "" {
			nameKeys[bareKey] = true
			if vendor != "" {
				if k := normalizeModelKey(vendor + " " + bare); k != "" {
					nameKeys[k] = true
				}
			}
		}
		for k := range nameKeys {
			idx.byCleanName[k] = append(idx.byCleanName[k], eff)
			if stripped := stripDateSuffix(k); stripped != "" && stripped != k {
				idx.byDateStrippedName[stripped] = append(idx.byDateStrippedName[stripped], eff)
			}
		}
	}
	return idx
}

// nativeEffortProviders are the built-in Catwalk maker providers trusted as
// an offline fallback before live_efforts.json has been fetched. Aggregators
// like Catwalk's own openrouter entry are excluded because their shipped
// effort lists lag behind live catalogs.
var nativeEffortProviders = map[string]string{
	"anthropic":  "anthropic",
	"openai":     "openai",
	"gemini":     "google",
	"xai":        "x-ai",
	"deepseek":   "deepseek",
	"zai":        "z-ai",
	"minimax":    "minimax",
	"moonshot":   "moonshotai",
	"moonshotai": "moonshotai",
	"mistral":    "mistralai",
}

// BuildEffortIndexFromCatalog builds an offline fallback index from Catwalk's
// native maker providers so models get accurate levels before the first live
// refresh completes.
func BuildEffortIndexFromCatalog(providers []catwalk.Provider) *LiveEffortIndex {
	var entries []LiveEffortEntry
	for _, provider := range providers {
		vendor, ok := nativeEffortProviders[string(provider.ID)]
		if !ok {
			continue
		}
		for _, model := range provider.Models {
			levels := model.ReasoningEffortLevels()
			if len(levels) == 0 {
				continue
			}
			id := model.ID
			if !strings.Contains(id, "/") {
				id = vendor + "/" + id
			}
			entries = append(entries, LiveEffortEntry{
				ID:      id,
				Name:    model.Name,
				Levels:  levels,
				Default: model.Reasoning.DefaultEffortLevel,
			})
		}
	}
	return BuildEffortIndex(entries)
}

// LookupExact finds an exact model ID match in the index (used for OpenRouter's
// own saved models so one OpenRouter model never borrows another's efforts).
func (idx *LiveEffortIndex) LookupExact(modelID string) (LiveEffort, bool) {
	if idx == nil || modelID == "" {
		return LiveEffort{}, false
	}
	id := strings.ToLower(strings.TrimSpace(modelID))
	if eff, ok := idx.byFullID[id]; ok {
		return cloneLiveEffort(eff), true
	}
	if base, _, ok := strings.Cut(id, ":"); ok {
		if eff, ok := idx.byFullID[base]; ok {
			return cloneLiveEffort(eff), true
		}
	}
	return LiveEffort{}, false
}

// Lookup finds dynamic effort levels for a model using only explicit
// per-model entries (never OpenRouter wildcards). When vendor is non-empty,
// matching is restricted to that maker's vendor namespace. When vendor is
// empty (routers and multi-maker hosts), lookup tries exact non-wildcard ID,
// bare ID consensus, cleaned display name consensus, and date-stripped
// consensus.
func (idx *LiveEffortIndex) Lookup(vendor, modelID, modelName string) (LiveEffort, bool) {
	if idx == nil {
		return LiveEffort{}, false
	}
	id := strings.ToLower(strings.TrimSpace(modelID))
	baseID, _, _ := strings.Cut(id, ":")
	idVendor, bare, hasSlash := strings.Cut(baseID, "/")
	if !hasSlash {
		bare = baseID
		idVendor = ""
	}
	bareKey := normalizeModelKey(bare)

	if vendor != "" {
		v := canonicalVendor(vendor)
		if bareKey != "" {
			if eff, ok := idx.byVendorBare[v+"/"+bareKey]; ok {
				return cloneLiveEffort(eff), true
			}
			if stripped := stripDateSuffix(bareKey); stripped != "" && stripped != bareKey {
				if eff, ok := idx.byVendorBare[v+"/"+stripped]; ok {
					return cloneLiveEffort(eff), true
				}
				if eff, ok := consensusEffort(idx.byVendorDateStrip[v+"/"+stripped]); ok {
					return eff, true
				}
			}
			if eff, ok := consensusEffort(idx.byVendorDateStrip[v+"/"+bareKey]); ok {
				return eff, true
			}
		}
		return LiveEffort{}, false
	}

	// Tier 1: exact vendor + bare ID match (explicit non-wildcard entries only).
	if idVendor != "" && bareKey != "" {
		if eff, ok := idx.byVendorBare[canonicalVendor(idVendor)+"/"+bareKey]; ok {
			return cloneLiveEffort(eff), true
		}
	}
	// Tier 2: normalized bare ID match across index.
	if bareKey != "" {
		if eff, ok := consensusEffort(idx.byBareID[bareKey]); ok {
			return eff, true
		}
	}
	// Tier 3: cleaned display name match.
	nameKey := normalizeModelKey(OpenRouterModelName(modelName))
	if nameKey != "" {
		if eff, ok := consensusEffort(idx.byCleanName[nameKey]); ok {
			return eff, true
		}
	}
	// Tier 4: date-stripped bare ID or cleaned display name consensus.
	for _, key := range []string{bareKey, nameKey} {
		if key == "" {
			continue
		}
		stripped := stripDateSuffix(key)
		if stripped == "" {
			continue
		}
		if stripped != key {
			if eff, ok := consensusEffort(idx.byBareID[stripped]); ok {
				return eff, true
			}
			if eff, ok := consensusEffort(idx.byCleanName[stripped]); ok {
				return eff, true
			}
		}
		if eff, ok := consensusEffort(idx.byDateStrippedBare[stripped]); ok {
			return eff, true
		}
		if eff, ok := consensusEffort(idx.byDateStrippedName[stripped]); ok {
			return eff, true
		}
	}
	return LiveEffort{}, false
}

func consensusEffort(list []LiveEffort) (LiveEffort, bool) {
	if len(list) == 0 {
		return LiveEffort{}, false
	}
	first := list[0]
	for _, other := range list[1:] {
		if !slices.Equal(first.Levels, other.Levels) {
			return LiveEffort{}, false
		}
	}
	return cloneLiveEffort(first), true
}

func cloneLiveEffort(e LiveEffort) LiveEffort {
	e.Levels = slices.Clone(e.Levels)
	return e
}

func canonicalVendor(vendor string) string {
	switch strings.ToLower(strings.TrimSpace(vendor)) {
	case "zai", "z-ai", "zhipu":
		return "z-ai"
	case "xai", "x-ai":
		return "x-ai"
	case "gemini", "google":
		return "google"
	case "moonshot", "moonshotai":
		return "moonshotai"
	case "mistral", "mistralai":
		return "mistralai"
	default:
		return strings.ToLower(strings.TrimSpace(vendor))
	}
}

var (
	parenTagPattern      = regexp.MustCompile(`\(([^)]*)\)`)
	letterDigitBoundary  = regexp.MustCompile(`([a-z])([0-9])`)
	digitLetterBoundary  = regexp.MustCompile(`([0-9])([a-z])`)
	nonAlnumRun          = regexp.MustCompile(`[^a-z0-9]+`)
	dateSuffixYYYYMMDD   = regexp.MustCompile(`-(?:19|20)\d{6}$`)
	dateSuffixMMDD       = regexp.MustCompile(`-(0[1-9]|1[0-2])(0[1-9]|[12]\d|3[01])$`)
	strippedParenContent = map[string]bool{
		"free":        true,
		"phala":       true,
		"orcarouter":  true,
		"thinking":    true,
		"tee":         true,
		"uncensored":  true,
		"abliterated": true,
		"heretic":     true,
		"exacto":      true,
	}
	strippedTokens = map[string]bool{
		"abliterated": true,
		"uncensored":  true,
		"heretic":     true,
		"cyber":       true,
		"tee":         true,
		"thinking":    true,
		"free":        true,
		"ultrafast":   true,
	}
)

// normalizeModelKey turns a model ID or display name into a canonical hyphenated
// token key so formatting differences ("Qwen3.8" vs "Qwen 3.8", "5.3" vs "5-3")
// and wrapper labels ("Abliterated", "Uncensored", "Cyber Post-Trained",
// "(Free)", "(Phala)", "(OrcaRouter)") match their base model while keeping
// distinct version numbers ("v4" vs "v4.1") strictly separate.
func normalizeModelKey(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "post-trained", " ")
	s = strings.ReplaceAll(s, "posttrained", " ")
	hadOrcaHost := strings.Contains(s, "(orcarouter)")
	s = parenTagPattern.ReplaceAllStringFunc(s, func(match string) string {
		inner := strings.TrimSpace(match[1 : len(match)-1])
		if strippedParenContent[inner] {
			return " "
		}
		return " " + inner + " "
	})
	if hadOrcaHost {
		s = strings.TrimPrefix(strings.TrimSpace(s), "orcacyber ")
	}
	s = letterDigitBoundary.ReplaceAllString(s, "${1}-${2}")
	s = digitLetterBoundary.ReplaceAllString(s, "${1}-${2}")
	s = nonAlnumRun.ReplaceAllString(s, "-")
	parts := strings.Split(strings.Trim(s, "-"), "-")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" || strippedTokens[p] {
			continue
		}
		out = append(out, p)
	}
	return strings.Join(out, "-")
}

// stripDateSuffix removes a trailing release-date tag (YYYYMMDD or MMDD) from
// a normalized key, leaving version numbers untouched.
func stripDateSuffix(key string) string {
	if s := dateSuffixYYYYMMDD.ReplaceAllString(key, ""); s != key {
		return s
	}
	if s := dateSuffixMMDD.ReplaceAllString(key, ""); s != key {
		return s
	}
	return key
}

// Live router URLs used by RefreshLiveEfforts. Tests leave them empty so they
// never hit the real network unless overridden.
var (
	trustedRouterLiveURL = func() string {
		if testing.Testing() {
			return ""
		}
		return "https://api.trustedrouter.com/v1/models?include=endpoints"
	}()
	obscurifyLiveURL = func() string {
		if testing.Testing() {
			return ""
		}
		return "https://obscurify.ai/v1"
	}()
)

type effortCacheState struct {
	fileRead bool
	fileMod  int64
	fileSize int64
	catalog  LiveEffortCatalog
	retryAt  time.Time
}

var (
	publicEfforts struct {
		sync.Mutex
		byPath map[string]*effortCacheState
		// onDemand caches the interactive "+ Add model" OpenRouter effort index
		// keyed by publicModelsURL so tests overriding the URL never collide.
		onDemandURL string
		onDemandIdx *LiveEffortIndex
	}
	effortsRefreshMu sync.Mutex
)

// LiveEfforts returns the last read LiveEffortCatalog saved at path without
// touching the network, or nil when path is empty or nothing was read yet.
func LiveEfforts(path string) *LiveEffortCatalog {
	if path == "" {
		return nil
	}
	publicEfforts.Lock()
	defer publicEfforts.Unlock()
	state := loadSavedEffortsLocked(path)
	if len(state.catalog.OpenRouter) == 0 && len(state.catalog.Provider) == 0 {
		return nil
	}
	return cloneEffortCatalog(&state.catalog)
}

// RefreshLiveEfforts refreshes OpenRouter's public effort catalog and any
// requested router vendor catalogs ("orcarouter", "trustedrouter",
// "obscurify") when stale, missing a requested vendor, or forced. Per-source
// timestamps ensure a partial failure never marks failed sources fresh. It
// saves the updated snapshot atomically at path and reports whether anything
// changed.
func RefreshLiveEfforts(ctx context.Context, path string, vendors []string, force bool) (bool, error) {
	if publicModelsURL == "" && orcaRouterPricesURL == "" && trustedRouterLiveURL == "" && obscurifyLiveURL == "" {
		return false, nil
	}
	effortsRefreshMu.Lock()
	defer effortsRefreshMu.Unlock()

	now := time.Now()
	publicEfforts.Lock()
	state := loadSavedEffortsLocked(path)
	orUpdated := state.catalog.OpenRouterUpdated
	if orUpdated.IsZero() && len(state.catalog.OpenRouter) > 0 {
		orUpdated = state.catalog.Updated
	}
	needOpenRouter := publicModelsURL != "" && (force || len(state.catalog.OpenRouter) == 0 || now.Sub(orUpdated) >= liveEffortsTTL)
	var dueVendors []string
	for _, vendor := range vendors {
		if !vendorLiveURLSet(vendor) {
			continue
		}
		pvUpdated := state.catalog.ProviderUpdated[vendor]
		if pvUpdated.IsZero() && state.catalog.Provider[vendor] != nil {
			pvUpdated = state.catalog.Updated
		}
		if force || state.catalog.Provider[vendor] == nil || now.Sub(pvUpdated) >= liveEffortsTTL {
			if !slices.Contains(dueVendors, vendor) {
				dueVendors = append(dueVendors, vendor)
			}
		}
	}
	waiting := !force && now.Before(state.retryAt)
	publicEfforts.Unlock()

	if (!needOpenRouter && len(dueVendors) == 0) || waiting {
		return false, nil
	}

	ctx, cancel := context.WithTimeout(ctx, liveEffortsTimeout)
	defer cancel()

	var (
		orEntries []LiveEffortEntry
		orOK      bool
		provData  = make(map[string]map[string]LiveEffort, len(dueVendors))
		firstErr  error
		mu        sync.Mutex
		wg        sync.WaitGroup
	)
	if needOpenRouter {
		wg.Go(func() {
			entries, err := readOpenRouterLiveEfforts(ctx, publicModelsURL)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			orEntries = entries
			orOK = true
		})
	}
	for _, vendor := range dueVendors {
		wg.Go(func() {
			var (
				entries map[string]LiveEffort
				err     error
			)
			switch vendor {
			case LiveEffortVendorOrcaRouter:
				entries, err = readOrcaRouterLiveEfforts(ctx, orcaRouterPricesURL)
			case LiveEffortVendorTrustedRouter:
				entries, err = readTrustedRouterLiveEfforts(ctx, trustedRouterLiveURL)
			case LiveEffortVendorObscurify:
				entries, err = readObscurifyLiveEfforts(ctx, obscurifyLiveURL)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			provData[vendor] = entries
		})
	}
	wg.Wait()

	publicEfforts.Lock()
	defer publicEfforts.Unlock()
	state = loadSavedEffortsLocked(path)
	if firstErr != nil {
		state.retryAt = now.Add(liveEffortsRetry)
	}
	if !orOK && len(provData) == 0 {
		return false, firstErr
	}
	prev := state.catalog
	next := LiveEffortCatalog{
		Updated:           now,
		OpenRouterUpdated: prev.OpenRouterUpdated,
		ProviderUpdated:   cloneProviderTimes(prev.ProviderUpdated),
		OpenRouter:        slices.Clone(prev.OpenRouter),
		Provider:          cloneProviderEfforts(prev.Provider),
	}
	if next.OpenRouterUpdated.IsZero() && len(prev.OpenRouter) > 0 {
		next.OpenRouterUpdated = prev.Updated
	}
	if orOK {
		next.OpenRouter = orEntries
		next.OpenRouterUpdated = now
		publicEfforts.onDemandURL = publicModelsURL
		publicEfforts.onDemandIdx = BuildEffortIndex(orEntries)
	}
	if len(provData) > 0 {
		if next.Provider == nil {
			next.Provider = make(map[string]map[string]LiveEffort, len(provData))
		}
		if next.ProviderUpdated == nil {
			next.ProviderUpdated = make(map[string]time.Time, len(provData))
		}
		// Preserve old per-provider timestamps for providers not refreshed here.
		for vendor := range prev.Provider {
			if _, ok := next.ProviderUpdated[vendor]; !ok {
				next.ProviderUpdated[vendor] = prev.Updated
			}
		}
		for vendor, entries := range provData {
			next.Provider[vendor] = entries
			next.ProviderUpdated[vendor] = now
		}
	}
	changed := !sameEffortCatalog(prev, next)
	state.catalog = next
	if path != "" {
		if saveErr := saveEfforts(path, next); saveErr != nil {
			if firstErr == nil {
				firstErr = saveErr
			}
		} else if info, statErr := os.Stat(path); statErr == nil {
			state.fileMod = info.ModTime().UnixNano()
			state.fileSize = info.Size()
		}
	}
	return changed, firstErr
}

func vendorLiveURLSet(vendor string) bool {
	switch vendor {
	case LiveEffortVendorOrcaRouter:
		return orcaRouterPricesURL != ""
	case LiveEffortVendorTrustedRouter:
		return trustedRouterLiveURL != ""
	case LiveEffortVendorObscurify:
		return obscurifyLiveURL != ""
	default:
		return false
	}
}

// cachedOrFetchOpenRouterEfforts returns an index built from OpenRouter's
// public effort list, reusing an in-memory copy for the current URL or
// fetching it on demand when empty and publicModelsURL is configured.
func cachedOrFetchOpenRouterEfforts(ctx context.Context) *LiveEffortIndex {
	publicEfforts.Lock()
	listURL := publicModelsURL
	if listURL == "" {
		publicEfforts.Unlock()
		return nil
	}
	if publicEfforts.onDemandIdx != nil && publicEfforts.onDemandURL == listURL {
		idx := publicEfforts.onDemandIdx
		publicEfforts.Unlock()
		return idx
	}
	publicEfforts.Unlock()

	fetchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	entries, err := readOpenRouterLiveEfforts(fetchCtx, listURL)
	if err != nil || len(entries) == 0 {
		return nil
	}
	built := BuildEffortIndex(entries)
	publicEfforts.Lock()
	publicEfforts.onDemandURL = listURL
	publicEfforts.onDemandIdx = built
	publicEfforts.Unlock()
	return built
}

// readOpenRouterLiveEfforts fetches OpenRouter's public /api/v1/models and
// extracts every model's active effort levels and default. Entries with
// supported_efforts: null are marked Wildcard so they apply only to exact
// OpenRouter lookups.
func readOpenRouterLiveEfforts(ctx context.Context, listURL string) ([]LiveEffortEntry, error) {
	var list struct {
		Data []openRouterModel `json:"data"`
	}
	if err := getJSON(ctx, listURL, &list); err != nil {
		return nil, err
	}
	entries := make([]LiveEffortEntry, 0, len(list.Data))
	for _, entry := range list.Data {
		if entry.ID == "" || !slices.Contains(entry.SupportedParameters, "reasoning") {
			continue
		}
		levels, def := openRouterLevels(entry)
		if len(levels) == 0 {
			continue
		}
		entries = append(entries, LiveEffortEntry{
			ID:       entry.ID,
			Name:     entry.Name,
			Levels:   levels,
			Default:  def,
			Wildcard: entry.Reasoning != nil && entry.Reasoning.SupportedEfforts == nil,
		})
	}
	return entries, nil
}

func loadSavedEffortsLocked(path string) *effortCacheState {
	if publicEfforts.byPath == nil {
		publicEfforts.byPath = make(map[string]*effortCacheState)
	}
	state, ok := publicEfforts.byPath[path]
	if !ok {
		state = &effortCacheState{}
		publicEfforts.byPath[path] = state
	}
	if path == "" {
		return state
	}
	info, statErr := os.Stat(path)
	if statErr != nil {
		state.fileRead = true
		return state
	}
	mod := info.ModTime().UnixNano()
	size := info.Size()
	if state.fileRead && state.fileMod == mod && state.fileSize == size {
		return state
	}
	state.fileRead = true
	state.fileMod = mod
	state.fileSize = size
	data, err := os.ReadFile(path)
	if err != nil {
		return state
	}
	var saved LiveEffortCatalog
	if json.Unmarshal(data, &saved) != nil {
		return state
	}
	state.catalog = saved
	return state
}

func saveEfforts(path string, saved LiveEffortCatalog) error {
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".live_efforts-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func cloneEffortCatalog(c *LiveEffortCatalog) *LiveEffortCatalog {
	if c == nil {
		return nil
	}
	out := &LiveEffortCatalog{
		Updated:           c.Updated,
		OpenRouterUpdated: c.OpenRouterUpdated,
		ProviderUpdated:   cloneProviderTimes(c.ProviderUpdated),
		OpenRouter:        make([]LiveEffortEntry, len(c.OpenRouter)),
		Provider:          cloneProviderEfforts(c.Provider),
	}
	for i, e := range c.OpenRouter {
		e.Levels = slices.Clone(e.Levels)
		out.OpenRouter[i] = e
	}
	return out
}

func cloneProviderTimes(in map[string]time.Time) map[string]time.Time {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]time.Time, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneProviderEfforts(in map[string]map[string]LiveEffort) map[string]map[string]LiveEffort {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]map[string]LiveEffort, len(in))
	for vendor, models := range in {
		cp := make(map[string]LiveEffort, len(models))
		for id, eff := range models {
			cp[id] = cloneLiveEffort(eff)
		}
		out[vendor] = cp
	}
	return out
}

func sameEffortCatalog(a, b LiveEffortCatalog) bool {
	if len(a.OpenRouter) != len(b.OpenRouter) || len(a.Provider) != len(b.Provider) {
		return false
	}
	for i := range a.OpenRouter {
		if a.OpenRouter[i].ID != b.OpenRouter[i].ID ||
			a.OpenRouter[i].Name != b.OpenRouter[i].Name ||
			a.OpenRouter[i].Default != b.OpenRouter[i].Default ||
			a.OpenRouter[i].Wildcard != b.OpenRouter[i].Wildcard ||
			!slices.Equal(a.OpenRouter[i].Levels, b.OpenRouter[i].Levels) {
			return false
		}
	}
	for vendor, ma := range a.Provider {
		mb, ok := b.Provider[vendor]
		if !ok || len(ma) != len(mb) {
			return false
		}
		for id, ea := range ma {
			eb, ok := mb[id]
			if !ok || ea.Default != eb.Default || ea.Thinking != eb.Thinking || ea.ExplicitNone != eb.ExplicitNone || !slices.Equal(ea.Levels, eb.Levels) {
				return false
			}
		}
	}
	return true
}

// resolveDynamicReasoning computes a model's catwalk.Reasoning from optional
// provider-declared effort levels, an optional live effort index, and whether
// the provider advertised reasoning support without a specific level list.
// When allowLookup is false, the public index is skipped so explicitly
// non-reasoning models stay without effort levels.
func resolveDynamicReasoning(explicit []string, explicitDefault string, explicitNone, supportsReasoning, allowLookup bool, id, name string, idx *LiveEffortIndex) catwalk.Reasoning {
	if explicitNone {
		return catwalk.Reasoning{}
	}
	if levels, def := NormalizeEffortLevels(explicit, explicitDefault); len(levels) > 0 {
		return catwalk.Reasoning{
			Thinking:           catwalk.ThinkingToggleable,
			EffortLevels:       catwalk.NewEffortLevels(levels...),
			DefaultEffortLevel: def,
		}
	}
	if allowLookup && idx != nil {
		if match, ok := idx.Lookup("", id, name); ok && len(match.Levels) > 0 {
			levels, def := NormalizeEffortLevels(match.Levels, cmp.Or(explicitDefault, match.Default))
			if len(levels) > 0 {
				return catwalk.Reasoning{
					Thinking:           catwalk.ThinkingToggleable,
					EffortLevels:       catwalk.NewEffortLevels(levels...),
					DefaultEffortLevel: def,
				}
			}
		}
	}
	if supportsReasoning {
		levels, def := NormalizeEffortLevels(fallbackEffortLevels, cmp.Or(explicitDefault, FallbackDefaultEffort))
		return catwalk.Reasoning{
			Thinking:           catwalk.ThinkingToggleable,
			EffortLevels:       catwalk.NewEffortLevels(levels...),
			DefaultEffortLevel: def,
		}
	}
	return catwalk.Reasoning{}
}
