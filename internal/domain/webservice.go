package domain

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The types of the web service (docs/adr/0021-http-api-serve.md). A
// WebProject is what a client works with; Project stays what one run of a
// pipeline gets.

var serviceID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// deviceName are the names Windows keeps for devices in every directory.
var deviceName = regexp.MustCompile(`^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`)

// ValidateServiceID checks the id of a project, chapter or job of the web
// service. Ids come from URLs and become file names, so nothing that could be
// a path passes: no separators, no dots, no upper case that some file systems
// ignore, no device names.
func ValidateServiceID(id string) error {
	if !serviceID.MatchString(id) || deviceName.MatchString(id) {
		return invalidf("id %q: want 1 to 64 of a-z, 0-9, - and _, beginning with a letter or a digit", id)
	}
	return nil
}

// WebChapterID is the id of the chapter with the given index in its project.
func WebChapterID(index int) string { return fmt.Sprintf("ch%03d", index) }

// maxTitleRunes bounds the titles of projects and chapters.
const maxTitleRunes = 200

// ValidateTitle checks a title given by a client.
func ValidateTitle(title string) error {
	if strings.TrimSpace(title) == "" {
		return invalidf("the title is empty")
	}
	if !utf8.ValidString(title) || strings.ContainsFunc(title, unicode.IsControl) {
		return invalidf("the title is not plain text")
	}
	if n := utf8.RuneCountInString(title); n > maxTitleRunes {
		return invalidf("the title has %d characters, at most %d are allowed", n, maxTitleRunes)
	}
	return nil
}

// WebProject is a project of the web service. Rights hold for every chapter
// uploaded without its own, except in a project FromCLI: see RightsTo.
type WebProject struct {
	ID        string       `json:"id"`
	Title     string       `json:"title"`
	Rights    RightsBasis  `json:"rights"`
	CreatedAt time.Time    `json:"created_at,omitzero"`
	FromCLI   bool         `json:"from_cli,omitempty"` // not created by the service
	Chapters  []WebChapter `json:"chapters"`
}

// Validate checks a project before it is created.
func (p WebProject) Validate() error {
	if err := ValidateServiceID(p.ID); err != nil {
		return err
	}
	if err := ValidateTitle(p.Title); err != nil {
		return err
	}
	if p.Rights == "" {
		return fmt.Errorf("%w: %w", ErrInvalid, ErrRightsRequired)
	}
	if !p.Rights.Valid() {
		return invalidf("unknown rights basis")
	}
	return nil
}

// RightsTo returns the rights declared for the source of a chapter, empty if
// there are none. In a project of the CLI they were declared for the file of
// that run, which says nothing about another one, so they are not inherited
// (docs/adr/0007-project-rights.md).
func (p WebProject) RightsTo(ch WebChapter) RightsBasis {
	if ch.Rights != "" || p.FromCLI {
		return ch.Rights
	}
	return p.Rights
}

// Chapter finds a chapter by its id.
func (p WebProject) Chapter(id string) (WebChapter, bool) {
	i := slices.IndexFunc(p.Chapters, func(c WebChapter) bool { return c.ID == id })
	if i < 0 {
		return WebChapter{}, false
	}
	return p.Chapters[i], true
}

// SourceFormat is the kind of an uploaded file.
type SourceFormat string

const (
	SourceTxt  SourceFormat = "txt"
	SourceDocx SourceFormat = "docx"
	SourceEpub SourceFormat = "epub"
)

// SourceFormatOf tells the format by the extension of a file name.
func SourceFormatOf(name string) (SourceFormat, error) {
	switch f := SourceFormat(strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")); f {
	case SourceTxt, SourceDocx, SourceEpub:
		return f, nil
	}
	return "", invalidf("unknown source format: want .txt, .docx or .epub")
}

// WebChapterStatus says what a chapter of the web service has so far.
type WebChapterStatus string

const (
	ChapterUploaded WebChapterStatus = "uploaded" // only the source
	ChapterDrawn    WebChapterStatus = "drawn"    // saved manga pages
)

// WebChapter describes one chapter of a project, without its text.
type WebChapter struct {
	ID    string `json:"id"`
	Index int    `json:"index"` // in the project, the order of the story
	Title string `json:"title,omitempty"`
	// FileName, Format, SourceChapter and Size describe the uploaded file. A
	// chapter drawn by the CLI has none, and cannot be generated here.
	FileName      string           `json:"file_name,omitempty"`
	Format        SourceFormat     `json:"format,omitempty"`
	SourceChapter int              `json:"source_chapter"` // index inside the file
	Size          int              `json:"size,omitempty"`
	Rights        RightsBasis      `json:"rights,omitempty"` // to this file, if declared with it
	CreatedAt     time.Time        `json:"created_at,omitzero"`
	Status        WebChapterStatus `json:"status"`
	// Drawn are the settings the saved pages were made with. Changing one
	// panel needs the same ones (Pipeline.RegenMangaPanel).
	Drawn *MangaSettings `json:"drawn_with,omitempty"`
}

// HasSource reports whether there is a file to generate the chapter from.
func (c WebChapter) HasSource() bool { return c.Format != "" }

// MangaSettings are the choices of a client about how a chapter looks.
type MangaSettings struct {
	ReadingDir ReadingDir `json:"reading_dir"`
	MangaStyle MangaStyle `json:"manga_style"`
	Style      string     `json:"style"` // words added to those of MangaStyle
}

// Validate checks settings given by a client.
func (s MangaSettings) Validate() error {
	if !s.ReadingDir.Valid() {
		return invalidf("unknown reading direction (want %s or %s)", ReadLTR, ReadRTL)
	}
	if !s.MangaStyle.Valid() {
		return invalidf("unknown manga style (want %s or %s)", StyleBWManga, StyleColorWebtoon)
	}
	if n := utf8.RuneCountInString(s.Style); n > maxEditRunes {
		return invalidf("the style has %d characters, at most %d are allowed", n, maxEditRunes)
	}
	return nil
}

// IllustrationsForChapter returns the pictures of a source document as seen
// from its chapter from, which has the index to in a project. As in
// CharacterBible.IllustrationsOf, places in later chapters do not count; those
// in earlier ones, which the project may not have, become places before the
// story.
func IllustrationsForChapter(ills []Illustration, from, to int) []Illustration {
	var out []Illustration
	for _, ill := range ills {
		var anchors []IllustrationAnchor
		for _, a := range ill.Anchors {
			switch {
			case a.Chapter > from:
				continue
			case a.Chapter == from:
				a.Chapter = to
			default:
				a.Chapter = 0
			}
			anchors = append(anchors, a)
		}
		if len(anchors) > 0 {
			ill.Anchors = anchors
			out = append(out, ill)
		}
	}
	return out
}

// JobKind is what a job does with a chapter.
type JobKind string

const (
	JobGenerate    JobKind = "generate"
	JobRegen       JobKind = "regen"
	JobEditBalloon JobKind = "edit-balloon"
)

// JobStatus is the state of a job.
type JobStatus string

const (
	JobQueued    JobStatus = "queued"
	JobRunning   JobStatus = "running"
	JobSucceeded JobStatus = "succeeded"
	JobFailed    JobStatus = "failed"
	JobCanceled  JobStatus = "canceled" // stopped with the service, not broken
)

// Final reports whether a job in this status never changes again.
func (s JobStatus) Final() bool {
	return s == JobSucceeded || s == JobFailed || s == JobCanceled
}

// jobNext lists the allowed transitions. A final status has none.
var jobNext = map[JobStatus][]JobStatus{
	JobQueued:  {JobRunning, JobFailed, JobCanceled},
	JobRunning: {JobSucceeded, JobFailed, JobCanceled},
}

// JobStage is how far a job got. A job that failed keeps the stage it failed
// at.
type JobStage string

const (
	StageQueued    JobStage = "queued"
	StageRunning   JobStage = "running"   // the pipeline is working
	StageExporting JobStage = "exporting" // the chapter is saved, its files are being written
	StageDone      JobStage = "done"
)

// JobError tells a client why a job stopped. It has neither text of the
// chapter nor paths.
type JobError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Job is one asynchronous change of a chapter.
type Job struct {
	ID           string    `json:"job_id"` // assigned by the store
	ProjectID    string    `json:"project"`
	ChapterID    string    `json:"chapter"`
	ChapterIndex int       `json:"chapter_index"`
	Kind         JobKind   `json:"kind"`
	Status       JobStatus `json:"status"`
	Stage        JobStage  `json:"stage"`
	RunID        string    `json:"run,omitempty"` // in the run journal
	SpentUSD     float64   `json:"spent_usd"`
	LimitUSD     float64   `json:"limit_usd"`
	CacheHits    int       `json:"cache_hits"`
	Error        *JobError `json:"error,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	StartedAt    time.Time `json:"started_at,omitzero"`
	FinishedAt   time.Time `json:"finished_at,omitzero"`
}

// NewJob is a queued job, not stored yet.
func NewJob(kind JobKind, projectID string, ch WebChapter, limitUSD float64, now time.Time) Job {
	return Job{
		ProjectID: projectID, ChapterID: ch.ID, ChapterIndex: ch.Index, Kind: kind,
		Status: JobQueued, Stage: StageQueued, LimitUSD: limitUSD, CreatedAt: now,
	}
}

func (j *Job) transition(to JobStatus) error {
	if !slices.Contains(jobNext[j.Status], to) {
		return invalidf("job %s cannot go from %s to %s", j.ID, j.Status, to)
	}
	j.Status = to
	return nil
}

// Start marks a queued job as running.
func (j *Job) Start(now time.Time) error {
	if err := j.transition(JobRunning); err != nil {
		return err
	}
	j.Stage, j.StartedAt = StageRunning, now
	return nil
}

// Export marks that the running job is done with the pipeline.
func (j *Job) Export() error {
	if j.Status != JobRunning {
		return invalidf("job %s is %s, it has nothing to export", j.ID, j.Status)
	}
	j.Stage = StageExporting
	return nil
}

// Succeed ends a running job.
func (j *Job) Succeed(now time.Time) error {
	if err := j.transition(JobSucceeded); err != nil {
		return err
	}
	j.Stage, j.FinishedAt = StageDone, now
	return nil
}

// Stop ends a job that did not get to the end: to is JobFailed or JobCanceled.
func (j *Job) Stop(to JobStatus, why JobError, now time.Time) error {
	if to != JobFailed && to != JobCanceled {
		return invalidf("job %s cannot stop as %s", j.ID, to)
	}
	if err := j.transition(to); err != nil {
		return err
	}
	j.Error, j.FinishedAt = &why, now
	return nil
}

// ChapterPanels is a drawn chapter as an editor of its panels needs it: what
// every panel shows and the lettering that can be changed. It is read-only.
type ChapterPanels struct {
	ChapterID  string      `json:"chapter_id"` // of the WebChapter
	ReadingDir ReadingDir  `json:"reading_dir"`
	MangaStyle MangaStyle  `json:"manga_style"`
	Pages      []PanelPage `json:"pages"`
}

// PanelPage is one page of ChapterPanels.
type PanelPage struct {
	Number int            `json:"number"`
	Layout LayoutTemplate `json:"layout"`
	Panels []PanelInfo    `json:"panels"` // in reading order
}

// PanelInfo is one panel. MangaChapter.FindPanel takes its Number and its ID.
type PanelInfo struct {
	Number     int           `json:"number"` // in the chapter, from 1
	ID         string        `json:"id"`
	Page       int           `json:"page"`
	Slot       AspectSlot    `json:"slot"`
	ShotType   ShotType      `json:"shot_type"`
	Action     string        `json:"action"`
	Characters []string      `json:"characters"` // ids in the character bible
	Balloons   []BalloonInfo `json:"balloons"`   // in reading order
	SFX        []SFXInfo     `json:"sfx"`
}

// BalloonInfo is one balloon. Index is what MangaChapter.WithBalloonText takes.
type BalloonInfo struct {
	Index   int         `json:"index"`
	Speaker string      `json:"speaker"` // id, empty for narration
	Kind    BalloonType `json:"kind"`
	Text    string      `json:"text"`
}

// SFXInfo is one sound effect. Index is what MangaChapter.WithSFXText takes.
type SFXInfo struct {
	Index int    `json:"index"`
	Text  string `json:"text"`
}

// maxActionRunes bounds the action shown to a client. It is one short sentence;
// a storyboard that copied a whole paragraph into it must not give it away.
const maxActionRunes = 200

// NewChapterPanels describes the valid storyboard of the chapter chapterID.
func NewChapterPanels(chapterID string, ch MangaChapter) ChapterPanels {
	out := ChapterPanels{ChapterID: chapterID, Pages: make([]PanelPage, 0, len(ch.Pages))}
	number := 0
	for i, page := range ch.Pages {
		if i == 0 {
			out.ReadingDir, out.MangaStyle = page.ReadingDir, page.Style
		}
		p := PanelPage{Number: page.PageNumber, Layout: page.LayoutTemplate, Panels: make([]PanelInfo, 0, len(page.Panels))}
		for _, panel := range page.Panels {
			number++
			p.Panels = append(p.Panels, newPanelInfo(number, panel))
		}
		out.Pages = append(out.Pages, p)
	}
	return out
}

func newPanelInfo(number int, p MangaPanel) PanelInfo {
	out := PanelInfo{
		Number: number, ID: p.PanelID, Page: p.PageNumber, Slot: p.AspectSlot, ShotType: p.ShotType, Action: strings.TrimSpace(p.Action),
		Characters: make([]string, 0, len(p.Characters)), Balloons: make([]BalloonInfo, 0, len(p.Balloons)), SFX: make([]SFXInfo, 0, len(p.SFX)),
	}
	if r := []rune(out.Action); len(r) > maxActionRunes {
		out.Action = string(r[:maxActionRunes]) + "…"
	}
	for _, c := range p.Characters {
		out.Characters = append(out.Characters, c.ID)
	}
	for _, b := range p.Balloons {
		out.Balloons = append(out.Balloons, BalloonInfo{Index: b.Order, Speaker: b.SpeakerID, Kind: b.Type, Text: b.Text})
	}
	slices.SortFunc(out.Balloons, func(a, b BalloonInfo) int { return a.Index - b.Index })
	for i, s := range p.SFX {
		out.SFX = append(out.SFX, SFXInfo{Index: i + 1, Text: s.Text})
	}
	return out
}

// CanonEntry is one chapter in the history of a character bible: a CanonLog
// without the bibles and hashes it keeps for reruns.
type CanonEntry struct {
	ProjectID    string `json:"project_id"`
	ChapterIndex int    `json:"chapter_index"`
	// Added are the ids of the characters the chapter brought. It is empty
	// also after the bible was changed by hand, see CanonChapter.
	Added []string `json:"added"`
}

// Entries lists the chapters in the order they first extended the canon.
func (l CanonLog) Entries() []CanonEntry {
	out := make([]CanonEntry, 0, len(l.Chapters))
	for _, c := range l.Chapters {
		out = append(out, CanonEntry{ProjectID: c.ProjectID, ChapterIndex: c.ChapterIndex, Added: append([]string{}, c.Added...)})
	}
	return out
}
