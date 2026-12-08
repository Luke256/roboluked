package llm

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// ModelTarget pairs a configured profile name and model identifier with its Client.
type ModelTarget struct {
	Profile     string
	Provider    string
	Model       string
	ServiceTier string
	Fallback    string
	Client      Client
}

// Router resolves named model profiles for each Agent execution mode and optional dynamic escalation.
type Router struct {
	profiles map[string]ModelTarget
	routes   map[string]string
	escalate string
}

// NewRouter constructs a validated Router from named profiles, per-mode route mappings,
// and an optional escalate target profile name.
func NewRouter(profiles map[string]ModelTarget, routes map[string]string, escalateProfile string) (*Router, error) {
	if len(profiles) == 0 {
		return nil, errors.New("llm router requires at least one model profile")
	}

	cleanProfiles := make(map[string]ModelTarget, len(profiles))
	for name, target := range profiles {
		key := strings.TrimSpace(name)
		if key == "" {
			return nil, errors.New("llm router profile name must not be empty")
		}
		if target.Client == nil {
			return nil, fmt.Errorf("llm router profile %q has nil client", key)
		}
		target.Profile = key
		target.Fallback = strings.TrimSpace(target.Fallback)
		cleanProfiles[key] = target
	}

	for name, target := range cleanProfiles {
		if target.Fallback == "" {
			continue
		}
		if _, ok := cleanProfiles[target.Fallback]; !ok {
			return nil, fmt.Errorf("llm profile %q fallback references unknown profile %q", name, target.Fallback)
		}
		visited := map[string]bool{name: true}
		cur := target.Fallback
		for cur != "" {
			if visited[cur] {
				return nil, fmt.Errorf("llm profile %q fallback cycle detected at %q", name, cur)
			}
			visited[cur] = true
			cur = cleanProfiles[cur].Fallback
		}
	}

	cleanRoutes := make(map[string]string, len(routes))
	for mode, profile := range routes {
		m := strings.TrimSpace(mode)
		p := strings.TrimSpace(profile)
		if m == "" || p == "" {
			continue
		}
		if _, ok := cleanProfiles[p]; !ok {
			return nil, fmt.Errorf("llm route %q references unknown profile %q", m, p)
		}
		cleanRoutes[m] = p
	}

	esc := strings.TrimSpace(escalateProfile)
	if esc != "" {
		if _, ok := cleanProfiles[esc]; !ok {
			return nil, fmt.Errorf("llm escalate route references unknown profile %q", esc)
		}
	}

	return &Router{
		profiles: cleanProfiles,
		routes:   cleanRoutes,
		escalate: esc,
	}, nil
}

// ForMode resolves the configured ModelTarget for an Agent execution mode
// ("chat", "ambient_chat", "auto_job", "llm_wrap", "search").
// Unmapped modes fall back to "fast".
func (r *Router) ForMode(mode string) (ModelTarget, error) {
	if r == nil {
		return ModelTarget{}, errors.New("llm router is nil")
	}
	profile := r.routes[mode]
	if profile == "" {
		profile = "fast"
	}
	target, ok := r.profiles[profile]
	if !ok {
		return ModelTarget{}, fmt.Errorf("llm profile %q not configured for mode %q", profile, mode)
	}
	return target, nil
}

// ForProfile resolves an explicitly named model profile (e.g. from a job's meta.model_profile).
func (r *Router) ForProfile(profile string) (ModelTarget, error) {
	if r == nil {
		return ModelTarget{}, errors.New("llm router is nil")
	}
	p := strings.TrimSpace(profile)
	if p == "" {
		return ModelTarget{}, errors.New("llm profile name must not be empty")
	}
	target, ok := r.profiles[p]
	if !ok {
		return ModelTarget{}, fmt.Errorf("llm profile %q not configured", p)
	}
	return target, nil
}

// FallbackChain returns the ordered fallback ModelTargets configured for startProfile,
// following each profile's Fallback reference while guarding against cycles.
func (r *Router) FallbackChain(startProfile string) []ModelTarget {
	if r == nil {
		return nil
	}
	cur, ok := r.profiles[strings.TrimSpace(startProfile)]
	if !ok || cur.Fallback == "" {
		return nil
	}
	visited := map[string]bool{cur.Profile: true}
	var chain []ModelTarget
	nextName := cur.Fallback
	for nextName != "" && !visited[nextName] {
		nextTarget, exists := r.profiles[nextName]
		if !exists {
			break
		}
		visited[nextName] = true
		chain = append(chain, nextTarget)
		nextName = nextTarget.Fallback
	}
	return chain
}

// EscalateTarget returns the target profile for dynamic handoff when configured
// and distinct in capability from currentProfile (same provider/model profiles such as
// strong_flex vs strong do not escalate to each other).
func (r *Router) EscalateTarget(currentProfile string) (ModelTarget, bool) {
	if r == nil || r.escalate == "" || r.escalate == currentProfile {
		return ModelTarget{}, false
	}
	target, ok := r.profiles[r.escalate]
	if !ok {
		return ModelTarget{}, false
	}
	if cur, exists := r.profiles[currentProfile]; exists &&
		cur.Model != "" &&
		strings.EqualFold(cur.Provider, target.Provider) &&
		strings.EqualFold(cur.Model, target.Model) {
		return ModelTarget{}, false
	}
	return target, true
}

// Summary formats a concise human-readable description of profiles and routes for startup logs.
func (r *Router) Summary() string {
	if r == nil {
		return ""
	}
	profileNames := make([]string, 0, len(r.profiles))
	for name := range r.profiles {
		profileNames = append(profileNames, name)
	}
	sort.Strings(profileNames)

	profileParts := make([]string, 0, len(profileNames))
	for _, name := range profileNames {
		t := r.profiles[name]
		tierSuffix := ""
		if tier := strings.ToLower(strings.TrimSpace(t.ServiceTier)); tier != "" && tier != "standard" {
			tierSuffix = "[" + tier + "]"
		}
		fallbackSuffix := ""
		if fb := strings.TrimSpace(t.Fallback); fb != "" {
			fallbackSuffix = "(fallback->" + fb + ")"
		}
		if t.Provider != "" {
			profileParts = append(profileParts, fmt.Sprintf("%s=%s/%s%s%s", name, t.Provider, t.Model, tierSuffix, fallbackSuffix))
		} else {
			profileParts = append(profileParts, fmt.Sprintf("%s=%s%s%s", name, t.Model, tierSuffix, fallbackSuffix))
		}
	}

	routeParts := make([]string, 0, 6)
	for _, mode := range []string{"chat", "ambient_chat", "auto_job", "llm_wrap", "search"} {
		if p := r.routes[mode]; p != "" {
			routeParts = append(routeParts, fmt.Sprintf("%s->%s", mode, p))
		}
	}
	if r.escalate != "" {
		routeParts = append(routeParts, fmt.Sprintf("escalate->%s", r.escalate))
	}

	return fmt.Sprintf("models=[%s] routes=[%s]", strings.Join(profileParts, ", "), strings.Join(routeParts, ", "))
}
