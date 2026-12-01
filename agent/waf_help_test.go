package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/skill"
)

// The shipped skill must parse: directory name waf-handling, a frontmatter name
// and a non-empty description (the description is the model-facing trigger).
func TestWafHandlingSkillShips(t *testing.T) {
	reg, err := skill.LoadDir(filepath.Join("..", "skills"))
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	var found *skill.Skill
	for _, s := range reg.List() {
		if filepath.Base(s.Dir) == wafHelpSkill {
			sc := s
			found = &sc
			break
		}
	}
	if found == nil {
		t.Fatalf("skill %q not loaded from skills/", wafHelpSkill)
	}
	if strings.TrimSpace(found.Name) == "" || strings.TrimSpace(found.Description) == "" {
		t.Fatalf("skill %q missing name/description: %+v", wafHelpSkill, found)
	}
	// The trigger must steer the model away from ARTEX's own platform blocks.
	if !strings.Contains(found.Description, "ARTEX platform control") {
		t.Errorf("description should exclude ARTEX platform blocks: %q", found.Description)
	}
}

// wafHelpBlock is gated on the skill file existing under the configured root.
func TestWafHelpBlockGate(t *testing.T) {
	orig := skillRoot
	defer func() { skillRoot = orig }()

	skillRoot = ""
	if wafHelpBlock() != "" {
		t.Error("no skill root configured must yield no nudge")
	}

	// Real skills dir -> nudge present and names the skill.
	SetSkillRoot(filepath.Join("..", "skills"))
	b := wafHelpBlock()
	if !strings.Contains(b, wafHelpSkill) || !strings.Contains(b, "Skill tool") {
		t.Fatalf("expected a nudge naming the skill, got %q", b)
	}

	// A root without the skill -> no nudge (never dangle).
	SetSkillRoot(t.TempDir())
	if wafHelpBlock() != "" {
		t.Error("missing skill on disk must yield no nudge")
	}
	_ = os.Stat // keep os import if the file is trimmed later
}
