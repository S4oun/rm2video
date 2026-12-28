package app

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// DefaultMaxUSD is the spending limit of a run whose caller set none, in the
// CLI and in the web service.
const DefaultMaxUSD = 1.0

// ErrorCode is the reason a request to the MangaService was refused, or a job
// stopped, for programs.
type ErrorCode string

// Codes of refused requests.
const (
	CodeInvalidRequest ErrorCode = "invalid_request"
	CodeNotFound       ErrorCode = "not_found"
	CodeAlreadyExists  ErrorCode = "already_exists"
	CodeJobActive      ErrorCode = "job_active"
	CodeNoSource       ErrorCode = "no_source"
	CodeNotDrawn       ErrorCode = "chapter_not_drawn"
	CodeBadFormat      ErrorCode = "unsupported_format"
	CodeBadSource      ErrorCode = "invalid_source"
	CodeStopping       ErrorCode = "shutting_down"
)

// Codes of stopped jobs. Some refuse a request too.
const (
	CodeChapterEdited  ErrorCode = "chapter_edited"
	CodeRightsRequired ErrorCode = "rights_required"
	CodeBudget         ErrorCode = "budget_exceeded"
	CodeLayout         ErrorCode = "layout_rejected"
	CodeSettings       ErrorCode = "settings_changed"
	CodeContentPolicy  ErrorCode = "content_policy"
	CodeMixedCast      ErrorCode = "mixed_cast"
	CodeBible          ErrorCode = "bible_not_saved"
	CodeExport         ErrorCode = "export_failed"
	CodeInterrupted    ErrorCode = "interrupted"
	CodeInternal       ErrorCode = "internal"
)

// ServiceError refuses a request to the MangaService. Message is for the
// client: it has neither paths nor text of a chapter. Err may have both.
type ServiceError struct {
	Code    ErrorCode
	Message string
	Err     error
}

func (e *ServiceError) Error() string {
	if e.Err == nil {
		return e.Message
	}
	return e.Message + ": " + e.Err.Error()
}

func (e *ServiceError) Unwrap() error { return e.Err }

// LogText leaves out Err, which may quote what the client sent.
func (e *ServiceError) LogText() string { return e.Message }

func refuse(code ErrorCode, format string, args ...any) error {
	return &ServiceError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// invalid makes a refusal of a broken domain rule. Such an error is written
// for whoever gave the value, so it is safe to return where only the values
// of the request are checked.
func invalid(err error) error {
	return &ServiceError{Code: CodeInvalidRequest, Message: err.Error()}
}

// ParseChapter reads one chapter of an uploaded file and the pictures of the
// document. An unreadable file or chapter is an error.
type ParseChapter func(format domain.SourceFormat, data []byte, chapter int) (domain.Chapter, []domain.Illustration, error)

// Canon is the character bible shared by the chapters of a project, during
// one run (MangaRequest.Canon).
type Canon interface {
	// Request makes the run extend the canon.
	Request(req *MangaRequest)
	// Save extends the canon with the bible of the finished chapter.
	Save(ctx context.Context, made domain.CharacterBible) error
	// Explain is given the error of a failed run, to prepare the next one.
	Explain(ctx context.Context, runErr error) error
}

// MangaService runs manga pipelines for the web service: it keeps projects,
// their chapters and a queue of jobs in this process. Every generation is one
// of Pipeline.RunManga, RegenMangaPanel and EditMangaText.
// See docs/adr/0021-http-api-serve.md.
//
// A chapter has at most one active job. Jobs of one project run one after
// another also with several Workers: a chapter extends the characters of
// those before it. Set the fields, call Start once, and Shutdown at the end.
type MangaService struct {
	Projects ports.ProjectStore
	JobStore ports.JobStore
	Manga    ports.MangaRepository
	Runs     ports.RunJournal
	Clock    ports.Clock
	Logger   *slog.Logger // nil drops everything

	Parse ParseChapter
	// NewPipeline returns a pipeline for one job. storyboarder is one of
	// Storyboarders.
	NewPipeline func(s domain.MangaSettings, storyboarder string, maxUSD float64) (*Pipeline, error)
	// Storyboarders are the names a request may choose from, the default
	// first. Without them every job gets the name "".
	Storyboarders []string
	// OpenCanon opens the canon of a project for a run of ch.
	OpenCanon func(ctx context.Context, projectID string, ch domain.Chapter, storyboarder string) (Canon, error)
	// CanonLog reads which chapters extended the canon of a project. A canon
	// nobody extended has an empty log.
	CanonLog func(ctx context.Context, projectID string) (domain.CanonLog, error)
	// Export writes the pages, the archive and the review sheet of a saved
	// chapter where ProjectStore reads them.
	Export func(ctx context.Context, proj domain.Project, res MangaResult) error

	DefaultStyle string // for a request without one, and for chapters of the CLI
	Workers      int    // 0 is 1: there is one GPU

	jobs jobQueue
}

func (s *MangaService) logger() *slog.Logger {
	if s.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return s.Logger
}

// CreateProject creates a project. An empty id is replaced with a new one.
func (s *MangaService) CreateProject(ctx context.Context, id, title string, rights domain.RightsBasis) (domain.WebProject, error) {
	if id == "" {
		id = "p-" + strings.ToLower(rand.Text()[:12])
	}
	p := domain.WebProject{
		ID: id, Title: strings.TrimSpace(title), Rights: rights, CreatedAt: s.Clock.Now(), Chapters: []domain.WebChapter{},
	}
	err := p.Validate()
	switch {
	case errors.Is(err, domain.ErrRightsRequired):
		return p, &ServiceError{Code: CodeRightsRequired, Message: "rights are required: own, licensed or public_domain", Err: err}
	case err != nil:
		return p, invalid(err)
	}
	err = s.Projects.CreateProject(ctx, p)
	if errors.Is(err, ports.ErrExists) {
		return p, refuse(CodeAlreadyExists, "project %s already exists", id)
	}
	if err != nil {
		return p, fmt.Errorf("create project: %w", err)
	}
	return p, nil
}

// ListProjects returns every project.
func (s *MangaService) ListProjects(ctx context.Context) ([]domain.WebProject, error) {
	out, err := s.Projects.WebProjects(ctx)
	if out == nil && err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	s.warnDamaged(ctx, err)
	return out, nil
}

// warnDamaged reports what a list had to leave out.
func (s *MangaService) warnDamaged(ctx context.Context, err error) {
	if err != nil {
		s.logger().LogAttrs(ctx, slog.LevelWarn, "damaged records left out", slog.Any("error", ports.LogError(err)))
	}
}

// Project returns a project with its chapters.
func (s *MangaService) Project(ctx context.Context, id string) (domain.WebProject, error) {
	if err := domain.ValidateServiceID(id); err != nil {
		return domain.WebProject{}, invalid(err)
	}
	p, err := s.Projects.WebProject(ctx, id)
	if errors.Is(err, ports.ErrNotFound) {
		return p, refuse(CodeNotFound, "there is no project %s", id)
	}
	if err != nil {
		return p, fmt.Errorf("load project %s: %w", id, err)
	}
	return p, nil
}

// Chapter returns a project and one of its chapters.
func (s *MangaService) Chapter(ctx context.Context, projectID, chapterID string) (domain.WebProject, domain.WebChapter, error) {
	if err := domain.ValidateServiceID(chapterID); err != nil {
		return domain.WebProject{}, domain.WebChapter{}, invalid(err)
	}
	p, err := s.Project(ctx, projectID)
	if err != nil {
		return p, domain.WebChapter{}, err
	}
	ch, ok := p.Chapter(chapterID)
	if !ok {
		return p, ch, refuse(CodeNotFound, "project %s has no chapter %s", projectID, chapterID)
	}
	return p, ch, nil
}

// Upload is a source file with one chapter to add to a project.
type Upload struct {
	FileName string
	Title    string // empty: the heading in the text
	Chapter  int    // index inside the file
	// Rights to this file. Empty stands for those of the project, which a
	// project of the CLI does not have: see domain.WebProject.RightsTo.
	Rights domain.RightsBasis
	Data   []byte
}

// AddChapter saves a source as the next chapter of a project. The file must
// have a readable chapter to draw.
func (s *MangaService) AddChapter(ctx context.Context, projectID string, up Upload) (domain.WebChapter, error) {
	proj, err := s.Project(ctx, projectID)
	if err != nil {
		return domain.WebChapter{}, err
	}
	if up.Rights != "" && !up.Rights.Valid() {
		return domain.WebChapter{}, refuse(CodeInvalidRequest, "unknown rights: want own, licensed or public_domain")
	}
	if !proj.RightsTo(domain.WebChapter{Rights: up.Rights}).Valid() {
		return domain.WebChapter{}, refuse(CodeRightsRequired,
			"project %s was made by rm2v, its rights were declared for other files; send rights to this one: own, licensed or public_domain", projectID)
	}
	format, err := domain.SourceFormatOf(up.FileName)
	if err != nil {
		return domain.WebChapter{}, &ServiceError{Code: CodeBadFormat, Message: "want a .txt, .docx or .epub file", Err: err}
	}
	if up.Chapter < 0 {
		return domain.WebChapter{}, refuse(CodeInvalidRequest, "chapter must be 0 or more")
	}
	up.Title = strings.TrimSpace(up.Title)
	if up.Title != "" {
		if err := domain.ValidateTitle(up.Title); err != nil {
			return domain.WebChapter{}, invalid(err)
		}
	}
	if format == domain.SourceTxt && (!utf8.Valid(up.Data) || slices.Contains(up.Data, 0)) {
		return domain.WebChapter{}, refuse(CodeBadSource, "the file is not UTF-8 text")
	}
	text, _, err := s.Parse(format, up.Data, up.Chapter)
	if err != nil {
		return domain.WebChapter{}, &ServiceError{
			Code: CodeBadSource, Message: fmt.Sprintf("chapter %d of the file cannot be read: it is missing or damaged, or this is not a valid .%s", up.Chapter, format), Err: err,
		}
	}
	if err := text.Validate(); err != nil {
		return domain.WebChapter{}, &ServiceError{Code: CodeBadSource, Message: fmt.Sprintf("chapter %d of the file has no text", up.Chapter), Err: err}
	}
	if up.Title == "" {
		up.Title = text.Title
	}
	ch, err := s.Projects.AddChapter(ctx, projectID, domain.WebChapter{
		Title: up.Title, FileName: baseName(up.FileName), Format: format, SourceChapter: up.Chapter, Size: len(up.Data),
		Rights: up.Rights, CreatedAt: s.Clock.Now(), Status: domain.ChapterUploaded,
	}, up.Data)
	if err != nil {
		return domain.WebChapter{}, fmt.Errorf("add a chapter to %s: %w", projectID, err)
	}
	return ch, nil
}

// baseName is a client's file name fit to be shown. It never becomes a path.
func baseName(name string) string {
	name = strings.ToValidUTF8(name[strings.LastIndexAny(name, `/\`)+1:], "")
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	const longest = 200
	if r := []rune(name); len(r) > longest {
		return string(r[len(r)-longest:]) // with the extension
	}
	return name
}

// Bible returns the characters of a project.
func (s *MangaService) Bible(ctx context.Context, projectID string) (domain.CharacterBible, error) {
	if _, err := s.Project(ctx, projectID); err != nil {
		return domain.CharacterBible{}, err
	}
	b, err := s.Projects.ProjectBible(ctx, projectID)
	if errors.Is(err, ports.ErrNotFound) {
		return b, refuse(CodeNotFound, "project %s has no character bible yet, generate a chapter first", projectID)
	}
	if err != nil {
		return b, bibleError("load the character bible", err)
	}
	return b, nil
}

// bibleError hides what a broken bible says about its characters.
func bibleError(what string, err error) error {
	if errors.Is(err, domain.ErrInvalid) {
		err = ports.HideFromLog(err, "the character bible is invalid")
	}
	return fmt.Errorf("%s: %w", what, err)
}

// CanonEntries lists the chapters that extended the characters of a project.
func (s *MangaService) CanonEntries(ctx context.Context, projectID string) ([]domain.CanonEntry, error) {
	if _, err := s.Project(ctx, projectID); err != nil {
		return nil, err
	}
	log, err := s.CanonLog(ctx, projectID)
	if err != nil {
		return nil, bibleError("load the log of the character bible", err)
	}
	return log.Entries(), nil
}

// ChapterPanels returns the panels of a drawn chapter with their lettering.
func (s *MangaService) ChapterPanels(ctx context.Context, projectID, chapterID string) (domain.ChapterPanels, error) {
	_, ch, err := s.Chapter(ctx, projectID, chapterID)
	if err != nil {
		return domain.ChapterPanels{}, err
	}
	notDrawn := refuse(CodeNotDrawn, "chapter %s has no pages yet, generate it first", chapterID)
	if ch.Status != domain.ChapterDrawn {
		return domain.ChapterPanels{}, notDrawn
	}
	saved, err := (&Pipeline{Manga: s.Manga}).LoadManga(ctx, projectID, ch.Index)
	if errors.Is(err, ports.ErrNotFound) {
		return domain.ChapterPanels{}, notDrawn
	}
	if err != nil {
		return domain.ChapterPanels{}, bibleError("open the chapter", err)
	}
	return domain.NewChapterPanels(ch.ID, saved.Chapter), nil
}

// PageNumbers lists the exported pages of a chapter.
func (s *MangaService) PageNumbers(ctx context.Context, projectID, chapterID string) ([]int, error) {
	_, ch, err := s.Chapter(ctx, projectID, chapterID)
	if err != nil {
		return nil, err
	}
	pages, err := s.Projects.PageNumbers(ctx, projectID, ch.Index)
	if err != nil {
		return nil, fmt.Errorf("list pages: %w", err)
	}
	return pages, nil
}

// Page returns the PNG of an exported page.
func (s *MangaService) Page(ctx context.Context, projectID, chapterID string, page int) ([]byte, error) {
	_, ch, err := s.Chapter(ctx, projectID, chapterID)
	if err != nil {
		return nil, err
	}
	data, err := s.Projects.PagePNG(ctx, projectID, ch.Index, page)
	if errors.Is(err, ports.ErrNotFound) {
		return nil, refuse(CodeNotFound, "chapter %s has no page %d", chapterID, page)
	}
	if err != nil {
		return nil, fmt.Errorf("load page %d: %w", page, err)
	}
	return data, nil
}

// CBZ returns the exported archive of a chapter.
func (s *MangaService) CBZ(ctx context.Context, projectID, chapterID string) ([]byte, error) {
	_, ch, err := s.Chapter(ctx, projectID, chapterID)
	if err != nil {
		return nil, err
	}
	data, err := s.Projects.ChapterCBZ(ctx, projectID, ch.Index)
	if errors.Is(err, ports.ErrNotFound) {
		return nil, refuse(CodeNotFound, "chapter %s has no pages yet, generate it first", chapterID)
	}
	if err != nil {
		return nil, fmt.Errorf("load the archive: %w", err)
	}
	return data, nil
}

// GenerateRequest asks to draw a whole chapter.
type GenerateRequest struct {
	Settings domain.MangaSettings
	// Storyboarder is one of MangaService.Storyboarders, or empty for the
	// default.
	Storyboarder string
	MaxUSD       float64
	// DiscardEdits as in MangaRequest.
	DiscardEdits bool
	// Illustrations uses the pictures of the document as references.
	Illustrations bool
}

// DefaultStoryboarder is the one of a request that names none.
func (s *MangaService) DefaultStoryboarder() string {
	if len(s.Storyboarders) == 0 {
		return ""
	}
	return s.Storyboarders[0]
}

// Generate queues a job that draws a chapter.
func (s *MangaService) Generate(ctx context.Context, projectID, chapterID string, req GenerateRequest) (domain.Job, error) {
	proj, ch, err := s.Chapter(ctx, projectID, chapterID)
	if err != nil {
		return domain.Job{}, err
	}
	if err := errors.Join(req.Settings.Validate(), checkLimit(req.MaxUSD)); err != nil {
		return domain.Job{}, invalid(err)
	}
	if req.Storyboarder == "" {
		req.Storyboarder = s.DefaultStoryboarder()
	} else if !slices.Contains(s.Storyboarders, req.Storyboarder) {
		return domain.Job{}, refuse(CodeInvalidRequest, "storyboarder %.40q is not available in this service: want one of %s",
			req.Storyboarder, strings.Join(s.Storyboarders, ", "))
	}
	if !ch.HasSource() {
		return domain.Job{}, refuse(CodeNoSource, "chapter %s was not uploaded here, so there is no text to draw", chapterID)
	}
	if !proj.RightsTo(ch).Valid() {
		return domain.Job{}, refuse(CodeRightsRequired, "chapter %s of project %s has no declared rights", chapterID, projectID)
	}
	return s.enqueue(ctx, domain.JobGenerate, proj, ch, req.MaxUSD,
		func(ctx context.Context) error {
			_, err := (&Pipeline{Manga: s.Manga}).checkNotEdited(ctx, projectID, ch.Index, req.DiscardEdits)
			if errors.Is(err, ErrMangaEdited) {
				return &ServiceError{Code: CodeChapterEdited, Message: messageEdited, Err: err}
			}
			return err
		},
		func(ctx context.Context, exporting func()) (MangaResult, error) {
			return s.generate(ctx, proj, ch, req, exporting)
		})
}

// RegenRequest asks for a new picture of one panel, see MangaRegenRequest.
type RegenRequest struct {
	Panel  string
	Take   *int
	MaxUSD float64
}

// Regen queues a job that draws one panel again.
func (s *MangaService) Regen(ctx context.Context, projectID, chapterID string, req RegenRequest) (domain.Job, error) {
	if req.Take != nil && (*req.Take < 0 || *req.Take > math.MaxInt32) {
		return domain.Job{}, refuse(CodeInvalidRequest, "seed must be a number from 0 to %d", math.MaxInt32)
	}
	return s.change(ctx, domain.JobRegen, projectID, chapterID, req.Panel, req.MaxUSD, nil,
		func(ctx context.Context, p *Pipeline, chapter int) (MangaResult, error) {
			res, _, err := p.RegenMangaPanel(ctx, projectID, MangaRegenRequest{Chapter: chapter, Panel: req.Panel, Take: req.Take})
			return res, err
		})
}

// EditRequest asks for another text in one panel, see MangaTextRequest.
type EditRequest struct {
	Panel        string
	Balloon, SFX int // exactly one is set, from 1
	Text         string
	MaxUSD       float64
}

// EditBalloon queues a job that changes the lettering of one panel.
func (s *MangaService) EditBalloon(ctx context.Context, projectID, chapterID string, req EditRequest) (domain.Job, error) {
	if (req.Balloon == 0) == (req.SFX == 0) || req.Balloon < 0 || req.SFX < 0 {
		return domain.Job{}, refuse(CodeInvalidRequest, "give exactly one of balloon and sfx, counted from 1")
	}
	return s.change(ctx, domain.JobEditBalloon, projectID, chapterID, req.Panel, req.MaxUSD,
		func(m domain.MangaAdaptation, panel domain.MangaPanel) error {
			var (
				edited domain.MangaChapter
				err    error
			)
			if req.SFX != 0 {
				edited, err = m.Chapter.WithSFXText(panel.PanelID, req.SFX, req.Text)
			} else {
				edited, err = m.Chapter.WithBalloonText(panel.PanelID, req.Balloon, req.Text)
			}
			if err != nil {
				return err
			}
			return firstViolation(domain.LintMangaChapter(edited, m.Bible), panel.PanelID)
		},
		func(ctx context.Context, p *Pipeline, chapter int) (MangaResult, error) {
			res, _, err := p.EditMangaText(ctx, projectID, MangaTextRequest{
				Chapter: chapter, Panel: req.Panel, Balloon: req.Balloon, SFX: req.SFX, Text: req.Text,
			})
			return res, err
		})
}

// firstViolation tells the client why the linter would stop an edit of a
// panel, nil if it would not. A violation names rules, ids and numbers, never
// the text. One in the panel itself comes first: the edit is its likely cause.
func firstViolation(violations []domain.LintViolation, panelID string) error {
	if len(violations) == 0 {
		return nil
	}
	i := slices.IndexFunc(violations, func(v domain.LintViolation) bool { return v.PanelID == panelID })
	return fmt.Errorf("%w: rule %s", domain.ErrInvalid, violations[max(i, 0)])
}

// change queues a job that changes one panel of a saved chapter. check, if
// set, looks at the request before that.
func (s *MangaService) change(
	ctx context.Context, kind domain.JobKind, projectID, chapterID, panelRef string, maxUSD float64,
	check func(domain.MangaAdaptation, domain.MangaPanel) error,
	run func(ctx context.Context, p *Pipeline, chapter int) (MangaResult, error),
) (domain.Job, error) {
	proj, ch, err := s.Chapter(ctx, projectID, chapterID)
	if err != nil {
		return domain.Job{}, err
	}
	if err := checkLimit(maxUSD); err != nil {
		return domain.Job{}, invalid(err)
	}
	if ch.Status != domain.ChapterDrawn {
		return domain.Job{}, refuse(CodeNotDrawn, "chapter %s has no pages yet, generate it first", chapterID)
	}
	return s.enqueue(ctx, kind, proj, ch, maxUSD,
		func(ctx context.Context) error {
			saved, err := (&Pipeline{Manga: s.Manga}).LoadManga(ctx, projectID, ch.Index)
			if err != nil {
				return bibleError("open the chapter", err)
			}
			panel, err := saved.Chapter.FindPanel(panelRef)
			if err == nil && check != nil {
				err = check(saved, panel)
			}
			if err != nil {
				return invalid(err)
			}
			return nil
		},
		func(ctx context.Context, exporting func()) (MangaResult, error) {
			// Again: a job that ended before this one was queued may have
			// drawn the chapter with other settings.
			_, ch, err := s.Chapter(ctx, projectID, chapterID)
			if err != nil {
				return MangaResult{}, err
			}
			settings := domain.MangaSettings{Style: s.DefaultStyle}
			if ch.Drawn != nil {
				settings = *ch.Drawn
			} else {
				saved, err := (&Pipeline{Manga: s.Manga}).LoadManga(ctx, projectID, ch.Index)
				if err != nil {
					return MangaResult{}, bibleError("open the chapter", err)
				}
				settings.MangaStyle, settings.ReadingDir = saved.Chapter.Pages[0].Style, saved.Chapter.Pages[0].ReadingDir
			}
			p, err := s.NewPipeline(settings, s.DefaultStoryboarder(), maxUSD)
			if err != nil {
				return MangaResult{}, fmt.Errorf("set up the pipeline: %w", err)
			}
			res, err := run(ctx, p, ch.Index)
			if err != nil {
				return res, err
			}
			exporting()
			return res, s.export(ctx, domain.Project{ID: projectID, Title: proj.Title}, res)
		})
}

// checkLimit applies the rule of the pipeline before a job is queued.
func checkLimit(maxUSD float64) error {
	if _, err := newBudget(maxUSD); err != nil {
		return errors.New("max_usd must be a positive number")
	}
	return nil
}

// generate is the job of Generate. As in the CLI, once the chapter is saved
// neither the canon nor the export depends on the other, and a shutdown no
// longer stops them: the chapter is paid for.
func (s *MangaService) generate(
	ctx context.Context, web domain.WebProject, ch domain.WebChapter, req GenerateRequest, exporting func(),
) (MangaResult, error) {
	data, err := s.Projects.ChapterSource(ctx, web.ID, ch.Index)
	if err != nil {
		return MangaResult{}, fmt.Errorf("load the source: %w", err)
	}
	text, illustrations, err := s.Parse(ch.Format, data, ch.SourceChapter)
	if err != nil {
		return MangaResult{}, ports.HideFromLog(err, "the saved source cannot be read")
	}
	text.ID, text.Index, text.Title = fmt.Sprintf("%s-ch%03d", web.ID, ch.Index), ch.Index, ch.Title
	proj := domain.Project{
		ID: web.ID, Title: web.Title, Source: domain.SourceRanobe, Rights: web.RightsTo(ch), Chapters: []domain.Chapter{text},
	}
	p, err := s.NewPipeline(req.Settings, req.Storyboarder, req.MaxUSD)
	if err != nil {
		return MangaResult{}, fmt.Errorf("set up the pipeline: %w", err)
	}
	if p.Storyboarder == nil {
		return MangaResult{}, ErrNoMangaSteps
	}
	run := MangaRequest{
		Chapter: ch.Index, ReadingDir: req.Settings.ReadingDir, Style: req.Settings.MangaStyle, DiscardEdits: req.DiscardEdits,
	}
	if req.Illustrations {
		run.Illustrations = domain.IllustrationsForChapter(illustrations, ch.SourceChapter, ch.Index)
	}
	canon, err := s.OpenCanon(ctx, web.ID, text, p.Storyboarder.Name())
	if err != nil {
		return MangaResult{}, bibleError("open the character bible", err)
	}
	canon.Request(&run)

	res, err := p.RunManga(ctx, proj, run)
	ctx = context.WithoutCancel(ctx)
	if res.CropFailures > 0 {
		s.logger().LogAttrs(ctx, slog.LevelWarn, "portraits not cut out, whole illustrations are used; the next generate tries again",
			slog.String("project", web.ID), slog.Int("chapter", ch.Index), slog.String("run", res.RunID), slog.Int("illustrations", res.CropFailures))
	}
	if err != nil {
		if errors.Is(err, domain.ErrMixedCast) {
			err = ports.HideFromLog(canon.Explain(ctx, err), domain.ErrMixedCast.Error())
		}
		return res, err
	}
	exporting()
	var drawnErr, bibleErr error
	if err := s.Projects.SetDrawn(ctx, web.ID, ch.Index, req.Settings); err != nil {
		drawnErr = &ServiceError{Code: CodeInternal, Message: messageInternal, Err: err}
		s.logger().LogAttrs(ctx, slog.LevelError, "chapter settings not saved", slog.String("project", web.ID), slog.Any("error", err))
	}
	if err := canon.Save(ctx, res.Bible); err != nil {
		bibleErr = &ServiceError{
			Code: CodeBible,
			Message: "the chapter is drawn and saved, but the character bible of the project was not updated; generate the chapter again; " +
				"if that does not help, see the log of the service: a killed process may have left a lock file that has to be deleted",
			Err: err,
		}
		s.logger().LogAttrs(ctx, slog.LevelError, "character bible not saved", slog.String("project", web.ID),
			slog.Any("error", ports.LogError(bibleError("save", err))))
	}
	return res, errors.Join(bibleErr, drawnErr, s.export(ctx, proj, res))
}

func (s *MangaService) export(ctx context.Context, proj domain.Project, res MangaResult) error {
	if err := s.Export(context.WithoutCancel(ctx), proj, res); err != nil {
		s.logger().LogAttrs(ctx, slog.LevelError, "export failed", slog.String("project", proj.ID),
			slog.Int("chapter", res.ChapterIndex), slog.Any("error", ports.LogError(err)))
		return &ServiceError{
			Code: CodeExport,
			Message: "the chapter is saved, but its files were not written; to write them for free, " +
				"generate it again or, if it has changes by hand, send edit-balloon with the text a balloon already has",
			Err: err,
		}
	}
	return nil
}
