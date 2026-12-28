package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

const (
	messageEdited = "the chapter has panels redrawn or lettering changed by hand; set discard_edits to replace it anyway"
	// messageInternal is for everything the client can do nothing about.
	messageInternal = "internal error, see the log of the service"
)

// jobWork does the job. exporting is called when the pipeline is done. The
// result tells what was spent also together with an error.
type jobWork func(ctx context.Context, exporting func()) (MangaResult, error)

type queuedJob struct {
	job  domain.Job
	work jobWork
}

// jobQueue is what the workers of a MangaService share.
type jobQueue struct {
	mu      sync.Mutex
	wake    *sync.Cond // on mu: the queue, busy or closed changed
	waiting []*queuedJob
	active  map[chapterKey]string // job id of every chapter with a waiting or running job
	busy    map[string]bool       // projects with a running job
	closed  bool                  // also before Start
	cancel  context.CancelFunc
	workers sync.WaitGroup
}

type chapterKey struct {
	project string
	chapter int
}

func keyOf(j domain.Job) chapterKey { return chapterKey{j.ProjectID, j.ChapterIndex} }

// Start ends the jobs an earlier process left behind and starts the workers.
// Canceling ctx does not stop them, Shutdown does.
func (s *MangaService) Start(ctx context.Context) error {
	if err := s.closeOldJobs(ctx); err != nil {
		return err
	}
	q := &s.jobs
	q.mu.Lock()
	defer q.mu.Unlock()
	q.wake = sync.NewCond(&q.mu)
	q.active, q.busy, q.closed = map[chapterKey]string{}, map[string]bool{}, false
	ctx, q.cancel = context.WithCancel(context.WithoutCancel(ctx))
	for range max(s.Workers, 1) {
		q.workers.Add(1)
		go func() {
			defer q.workers.Done()
			for t := s.next(); t != nil; t = s.next() {
				s.run(ctx, t)
			}
		}()
	}
	return nil
}

// closeOldJobs ends jobs that nobody works on any more. One that never began
// is canceled. A running one failed: how far it got is not known, what it
// spent is in the run journal. A journal that cannot be read only leaves that
// unknown: one damaged project must not keep the others from being served.
func (s *MangaService) closeOldJobs(ctx context.Context) error {
	jobs, err := s.JobStore.Jobs(ctx, "")
	if jobs == nil && err != nil {
		return fmt.Errorf("look for interrupted jobs: %w", err)
	}
	s.warnDamaged(ctx, err)
	for _, job := range jobs {
		if job.Status.Final() {
			continue
		}
		to, why := domain.JobCanceled, "the service stopped before the job began"
		if job.Status == domain.JobRunning {
			to, why = domain.JobFailed, "the service stopped during the job; repeat the request, what was paid for is in the cache"
			if err := s.findRun(ctx, &job); err != nil {
				// Nor does a new run start before that is repaired: Pipeline.startRun.
				why = "the service stopped during the job; what it spent is not known, because the run journal of the project is damaged; " +
					"see the log of the service, the journal has to be repaired before the request is repeated"
				s.logger().LogAttrs(ctx, slog.LevelWarn, "run of an interrupted job not found", slog.String("job", job.ID),
					slog.String("project", job.ProjectID), slog.Any("error", ports.LogError(err)))
			}
		}
		if err := job.Stop(to, domain.JobError{Code: string(CodeInterrupted), Message: why}, s.Clock.Now()); err != nil {
			return fmt.Errorf("close job %s: %w", job.ID, err)
		}
		if err := s.JobStore.UpdateJob(ctx, job); err != nil {
			return fmt.Errorf("close job %s: %w", job.ID, err)
		}
	}
	return nil
}

// findRun takes the run of a job from the journal, for a job that did not
// live to report it.
func (s *MangaService) findRun(ctx context.Context, job *domain.Job) error {
	runs, err := s.Runs.Runs(ctx, job.ProjectID)
	if err != nil {
		return fmt.Errorf("find the run of job %s: %w", job.ID, err)
	}
	for _, rec := range slices.Backward(runs) {
		if rec.Chapter != job.ChapterIndex || rec.StartedAt.Before(job.StartedAt) {
			continue
		}
		job.RunID, job.SpentUSD = rec.ID, rec.SpentUSD
		var l Ledger
		if json.Unmarshal(rec.Ledger, &l) == nil {
			job.CacheHits = l.CacheHits()
		}
		return nil
	}
	return nil
}

// enqueue queues work on a chapter. check runs once no other job can change
// the chapter, and may refuse.
func (s *MangaService) enqueue(
	ctx context.Context, kind domain.JobKind, proj domain.WebProject, ch domain.WebChapter, maxUSD float64,
	check func(context.Context) error, work jobWork,
) (domain.Job, error) {
	q := &s.jobs
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.wake == nil || q.closed {
		return domain.Job{}, refuse(CodeStopping, "the service is stopping, no new jobs are taken")
	}
	job := domain.NewJob(kind, proj.ID, ch, maxUSD, s.Clock.Now())
	if other, ok := q.active[keyOf(job)]; ok {
		return domain.Job{}, refuse(CodeJobActive, "chapter %s is being changed by %s, wait for it to end", ch.ID, other)
	}
	if err := check(ctx); err != nil {
		return domain.Job{}, err
	}
	id, err := s.JobStore.CreateJob(ctx, job)
	if err != nil {
		return domain.Job{}, fmt.Errorf("save the job: %w", err)
	}
	job.ID = id
	q.active[keyOf(job)] = id
	q.waiting = append(q.waiting, &queuedJob{job: job, work: work})
	q.wake.Signal()
	return job, nil
}

// next waits for a job whose project has no other running. It is nil when the
// service stops.
func (s *MangaService) next() *queuedJob {
	q := &s.jobs
	q.mu.Lock()
	defer q.mu.Unlock()
	for !q.closed {
		i := slices.IndexFunc(q.waiting, func(t *queuedJob) bool { return !q.busy[t.job.ProjectID] })
		if i >= 0 {
			t := q.waiting[i]
			q.waiting = slices.Delete(q.waiting, i, i+1)
			q.busy[t.job.ProjectID] = true
			return t
		}
		q.wake.Wait()
	}
	return nil
}

// run works on one job to its end.
func (s *MangaService) run(ctx context.Context, t *queuedJob) {
	job := &t.job
	res, err := MangaResult{}, job.Start(s.Clock.Now())
	if err == nil {
		// Without a trace of the start nothing may be paid for.
		err = s.save(ctx, *job)
	}
	if err == nil {
		res, err = s.work(ctx, t)
	}
	if res.RunID != "" {
		job.RunID, job.SpentUSD, job.CacheHits = res.RunID, res.Ledger.Total(), res.Ledger.CacheHits()
	}

	level := slog.LevelInfo
	now := s.Clock.Now()
	if err == nil {
		err = job.Succeed(now)
	} else {
		status, why := stopReason(ctx, err)
		level = slog.LevelWarn
		if why.Code == string(CodeInternal) {
			level = slog.LevelError
		}
		err = errors.Join(err, job.Stop(status, why, now))
	}
	s.finish(ctx, *job)
	attrs := []slog.Attr{
		slog.String("job", job.ID), slog.String("project", job.ProjectID), slog.Int("chapter", job.ChapterIndex),
		slog.String("kind", string(job.Kind)), slog.String("status", string(job.Status)), slog.String("run", job.RunID),
	}
	if err != nil {
		attrs = append(attrs, slog.Any("error", ports.LogError(err)))
	}
	s.logger().LogAttrs(ctx, level, "job finished", attrs...)
}

// work calls the job's work. A panic there ends the job, not the service.
func (s *MangaService) work(ctx context.Context, t *queuedJob) (res MangaResult, err error) {
	job := &t.job
	defer func() {
		if v := recover(); v != nil {
			// The value may quote what was being worked on.
			s.logger().LogAttrs(ctx, slog.LevelError, "job panicked", slog.String("job", job.ID),
				slog.String("type", fmt.Sprintf("%T", v)), slog.String("stack", string(debug.Stack())))
			res, err = MangaResult{}, errors.Join(fmt.Errorf("job %s panicked", job.ID), s.findRun(context.WithoutCancel(ctx), job))
		}
	}()
	return t.work(ctx, func() {
		// Only progress: a failure to save it must not lose a paid chapter.
		if err := errors.Join(job.Export(), s.save(ctx, *job)); err != nil {
			s.logger().LogAttrs(ctx, slog.LevelWarn, "job progress not saved", slog.String("job", job.ID), slog.Any("error", err))
		}
	})
}

// save writes the state of a job, also while the service stops.
func (s *MangaService) save(ctx context.Context, job domain.Job) error {
	if err := s.JobStore.UpdateJob(context.WithoutCancel(ctx), job); err != nil {
		return fmt.Errorf("save job %s: %w", job.ID, err)
	}
	return nil
}

// finish saves the end of a running job and lets the next one of its chapter
// and project in. Both happen under the lock: a client that sees the end can
// ask for the next change at once.
func (s *MangaService) finish(ctx context.Context, job domain.Job) {
	q := &s.jobs
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := s.save(ctx, job); err != nil {
		// Start of the next process closes it.
		s.logger().LogAttrs(ctx, slog.LevelError, "end of a job not saved", slog.String("job", job.ID), slog.Any("error", err))
	}
	delete(q.active, keyOf(job))
	delete(q.busy, job.ProjectID)
	q.wake.Broadcast()
}

// Shutdown takes no more jobs, cancels those that wait and those that run,
// and waits for the latter until ctx ends.
func (s *MangaService) Shutdown(ctx context.Context) error {
	q := &s.jobs
	q.mu.Lock()
	if q.wake == nil || q.closed {
		q.mu.Unlock()
		return nil
	}
	q.closed = true
	waiting := q.waiting
	q.waiting = nil
	q.cancel()
	q.wake.Broadcast()
	q.mu.Unlock()

	var errs []error
	for _, t := range waiting {
		why := domain.JobError{Code: string(CodeInterrupted), Message: "the service stopped before the job began"}
		errs = append(errs, t.job.Stop(domain.JobCanceled, why, s.Clock.Now()), s.save(ctx, t.job))
	}
	done := make(chan struct{})
	go func() {
		q.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		errs = append(errs, fmt.Errorf("wait for running jobs: %w", ctx.Err()))
	}
	return errors.Join(errs...)
}

// Job returns one job.
func (s *MangaService) Job(ctx context.Context, id string) (domain.Job, error) {
	if err := domain.ValidateServiceID(id); err != nil {
		return domain.Job{}, invalid(err)
	}
	job, err := s.JobStore.Job(ctx, id)
	if errors.Is(err, ports.ErrNotFound) {
		return job, refuse(CodeNotFound, "there is no job %s", id)
	}
	if err != nil {
		return job, fmt.Errorf("load job %s: %w", id, err)
	}
	return job, nil
}

// ProjectJobs returns the jobs of a project, oldest first.
func (s *MangaService) ProjectJobs(ctx context.Context, projectID string) ([]domain.Job, error) {
	if _, err := s.Project(ctx, projectID); err != nil {
		return nil, err
	}
	jobs, err := s.JobStore.Jobs(ctx, projectID)
	if jobs == nil && err != nil {
		return nil, fmt.Errorf("list jobs of %s: %w", projectID, err)
	}
	s.warnDamaged(ctx, err)
	return jobs, nil
}

// ChapterJobs returns the jobs of a chapter, oldest first.
func (s *MangaService) ChapterJobs(ctx context.Context, projectID, chapterID string) ([]domain.Job, error) {
	if _, _, err := s.Chapter(ctx, projectID, chapterID); err != nil {
		return nil, err
	}
	jobs, err := s.ProjectJobs(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(jobs, func(j domain.Job) bool { return j.ChapterID != chapterID }), nil
}

// stopReason tells how a job ends with err and what the client is told. The
// text of err itself never goes there: it may quote the chapter, the answer of
// a model or a path.
func stopReason(ctx context.Context, err error) (domain.JobStatus, domain.JobError) {
	fail := func(code ErrorCode, format string, args ...any) (domain.JobStatus, domain.JobError) {
		return domain.JobFailed, domain.JobError{Code: string(code), Message: fmt.Sprintf(format, args...)}
	}
	var (
		se *ServiceError
		be *BudgetError
	)
	switch {
	case errors.As(err, &se): // the chapter is saved, so also if ctx is canceled
		return fail(se.Code, "%s", se.Message)
	case ctx.Err() != nil && errors.Is(err, context.Canceled):
		return domain.JobCanceled, domain.JobError{
			Code: string(CodeInterrupted), Message: "the service stopped during the job; repeat the request, what was paid for is in the cache",
		}
	case errors.As(err, &be):
		return fail(CodeBudget, "step %s may cost up to $%.4f, and $%.4f of the limit of $%.4f is spent; "+
			"repeat with a higher max_usd, what was paid for is in the cache", be.Step, be.EstimateUSD, be.SpentUSD, be.LimitUSD)
	case errors.Is(err, domain.ErrRightsRequired):
		return fail(CodeRightsRequired, "the rights to the source are not declared, nothing was sent to providers")
	case errors.Is(err, ErrMangaEdited):
		return fail(CodeChapterEdited, messageEdited)
	case errors.Is(err, ErrMangaLint):
		return fail(CodeLayout, "the storyboard breaks the manga rules, nothing was drawn or changed")
	case errors.Is(err, ErrMangaSettings):
		return fail(CodeSettings, "the chapter was drawn with other image or page settings of the service; generate it again")
	case errors.Is(err, ports.ErrContentPolicy):
		return fail(CodeContentPolicy, "the provider declined the content, repeating the request will not help")
	// Only the operator can help, so the code stays CodeInternal.
	case errors.Is(err, ports.ErrNotSignedIn):
		return fail(CodeInternal, "the storyboarder of the service is not signed in; whoever runs the service has to sign it in, then repeat the request")
	case errors.Is(err, ports.ErrAnswerWithheld):
		return fail(CodeInternal, "the answer of the storyboarder had private data of the service in it and was discarded; repeat the request")
	case errors.Is(err, domain.ErrMixedCast):
		return fail(CodeMixedCast, "the chapter and the character bible mix up two characters, nothing was drawn; "+
			"repeat the request to start from the bible as it is now")
	}
	return fail(CodeInternal, messageInternal)
}
