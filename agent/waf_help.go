package agent

import (
	"os"
	"path/filepath"
)

// wafHelpSkill is the directory/name of the skill wafHelpBlock points at. It is
// seeded visible to worker/planner/pentest (db.builtinSkillVisibility).
const wafHelpSkill = "waf-handling"

// skillRoot is the root skills directory, set once at startup by the server
// (SetSkillRoot) — the agent package deliberately does not import config. Empty
// disables the skill-presence check and thus the nudge.
var skillRoot string

// SetSkillRoot records the skills directory used to gate code-owned skill nudges
// (e.g. wafHelpBlock). Called once from the server, like the other agent-package
// globals it wires (ToolAugment, ToolResolve).
func SetSkillRoot(dir string) { skillRoot = dir }

// wafHelpNudge is the code-owned reminder appended to execution agents' system
// prompts so a target-side block reliably routes to the waf-handling skill
// instead of the agent giving up or thrashing. It deliberately excludes ARTEX's
// own platform blocks, which carry their own "[ARTEX platform control, ...]"
// framing and must never be worked around.
const wafHelpNudge = "\n\nIf a target request is blocked or filtered by a target-side defensive control " +
	"(WAF/CDN 403/406, 429 rate-limit, bot/captcha challenge, or resets that appear only after certain requests) " +
	"during authorized in-scope testing, invoke the Skill tool with the '" + wafHelpSkill + "' skill before concluding or stopping. " +
	"This does NOT apply to ARTEX platform blocks marked '[ARTEX platform control, not target defense]' — never work around those."

// wafHelpBlock returns wafHelpNudge when the waf-handling skill is present on
// disk under the configured skill root, and "" otherwise, so the nudge never
// references a skill the agents cannot invoke (e.g. after the skill is deleted,
// or before SetSkillRoot is wired).
func wafHelpBlock() string {
	if skillRoot == "" {
		return ""
	}
	if _, err := os.Stat(filepath.Join(skillRoot, wafHelpSkill, "SKILL.md")); err != nil {
		return ""
	}
	return wafHelpNudge
}
