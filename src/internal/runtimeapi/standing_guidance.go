package runtimeapi

const MaxStandingGuidanceBytes = 1024
const MaxStandingGuidanceExcerpts = 4
const RecordStandingGuidanceAction = "record_standing_guidance"

// StandingGuidanceSelection annotates an ordinary Root delegation with exact
// authenticated operator wording. The service validates current saved scope.
type StandingGuidanceSelection struct {
	Texts            []string `json:"texts"`
	Supersedes       []string `json:"supersedes_ids,omitempty"`
	LegacySupersedes string   `json:"supersedes,omitempty"`
	ProjectWide      bool     `json:"project_wide,omitempty"`
}
