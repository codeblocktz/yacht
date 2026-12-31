package app

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/codeblocktz/yacht/internal/guard"
	"github.com/codeblocktz/yacht/internal/store/dbgen"
)

// Deploy on push.
//
// A Git host calls one URL per app when a branch moves; if the branch is the
// one the app builds from, that is a redeploy. Everything a person's redeploy
// goes through — admission, the fenced build, the rollout check — a push goes
// through too. The only new thing here is deciding whether a request is a push
// this app should act on.

// Hook refusals the web layer turns into status codes.
var (
	// ErrHookUnauthorized covers an unknown hook and a signature that does not
	// match alike. Telling the two apart would tell a caller which app ids
	// have a hook without their knowing its secret.
	ErrHookUnauthorized = errors.New("app: this push is not signed with the app's webhook secret")

	// ErrNotGitApp means the app has no repository for a push to be about.
	ErrNotGitApp = errors.New("app: only an app built from a repository can deploy on push")
)

// PushTriggerPrefix starts the trigger, and revision, of a push deployment.
const PushTriggerPrefix = "push:"

// Hook is what the settings page shows about an app's webhook. The secret is
// not in it: it is shown once, when it is made, and never read back to a page.
type Hook struct {
	Enabled   bool
	CreatedAt time.Time

	// LastDelivery is what the last push did, in a sentence, and when.
	LastDelivery   string
	LastDeliveryAt time.Time

	// Pending is a push waiting for the deploy in flight to end.
	Pending bool
}

// Push is one delivery, as the web layer received it.
type Push struct {
	// Event is the host's own name for it: X-GitHub-Event, X-Gitea-Event or
	// X-Gitlab-Event. Empty when none was sent.
	Event string

	// Signature is X-Hub-Signature-256 (GitHub, Gitea, Forgejo, Bitbucket
	// Server) or X-Gitea-Signature: an HMAC-SHA256 of the body.
	Signature string

	// Token is X-Gitlab-Token, which GitLab sends as the secret itself.
	Token string

	Body []byte

	// via is how the push arrived, for the admission: the app's own webhook
	// unless the GitHub App's says otherwise.
	via AdmitTrigger
}

// GitHook reports an app's webhook.
func (s *Service) GitHook(ctx context.Context, ownerID, name string) (Hook, error) {
	a, err := s.Get(ctx, ownerID, name)
	if err != nil {
		return Hook{}, err
	}
	row, err := s.q.GetAppHook(ctx, dbgen.GetAppHookParams{OwnerID: ownerID, AppID: a.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Hook{}, nil
	}
	if err != nil {
		return Hook{}, fmt.Errorf("app: read webhook: %w", err)
	}
	// A row with no secret is only the last push through the GitHub App, or
	// one waiting behind a deploy: there is no webhook of the app's own.
	h := Hook{
		Enabled: row.Secret != nil, CreatedAt: row.CreatedAt,
		LastDelivery: row.LastDelivery, Pending: row.PendingAt.Valid,
	}
	if row.LastDeliveryAt.Valid {
		h.LastDeliveryAt = row.LastDeliveryAt.Time
	}
	return h, nil
}

// EnableGitHook gives an app a webhook, or a new secret for the one it has,
// and returns the secret. It is the only time the secret is available in the
// clear: the page shows it once, to be pasted into the Git host.
func (s *Service) EnableGitHook(ctx context.Context, ownerID, name string) (string, error) {
	a, err := s.Get(ctx, ownerID, name)
	if err != nil {
		return "", err
	}
	if a.Source != SourceGit {
		return "", ErrNotGitApp
	}
	if !s.keeper.Configured() {
		return "", ErrNoSecretKey
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("app: generate webhook secret: %w", err)
	}
	secret := hex.EncodeToString(raw)
	sealed, err := s.keeper.Seal(secret)
	if err != nil {
		return "", fmt.Errorf("app: seal webhook secret: %w", err)
	}
	if _, err := s.q.UpsertAppHook(ctx, dbgen.UpsertAppHookParams{
		AppID: a.ID, OwnerID: ownerID, Secret: sealed,
	}); err != nil {
		return "", fmt.Errorf("app: store webhook: %w", err)
	}
	s.log.Info("webhook secret issued", slog.String("app", name))
	return secret, nil
}

// DisableGitHook removes an app's webhook. A Git host still calling it is
// refused from then on, the same as one that never had the secret.
func (s *Service) DisableGitHook(ctx context.Context, ownerID, name string) error {
	a, err := s.Get(ctx, ownerID, name)
	if err != nil {
		return err
	}
	if _, err := s.q.DeleteAppHook(ctx, dbgen.DeleteAppHookParams{OwnerID: ownerID, AppID: a.ID}); err != nil {
		return fmt.Errorf("app: remove webhook: %w", err)
	}
	s.log.Info("webhook removed", slog.String("app", name))
	return nil
}

// pushPayload is the part of a push event every host agrees on. GitHub, Gitea,
// Forgejo and GitLab all send ref and after; GitHub and Gitea add deleted.
type pushPayload struct {
	Ref     string `json:"ref"`
	After   string `json:"after"`
	Deleted bool   `json:"deleted"`

	// What the push changed, for an app with watch paths. Every host sends
	// commits with the files each added, removed and modified; GitLab and
	// Gitea also say how many commits there were in all, since they send at
	// most twenty.
	Commits []struct {
		Added    []string `json:"added"`
		Removed  []string `json:"removed"`
		Modified []string `json:"modified"`
	} `json:"commits"`
	TotalCommitsCount *int `json:"total_commits_count"`
	TotalCommits      *int `json:"total_commits"`
	Forced            bool `json:"forced"`
	Created           bool `json:"created"`
}

// githubCommitCap is the most commits GitHub lists in one push event.
const githubCommitCap = 2048

// changedFiles is every file the push touched, and whether that is all of
// them.
//
// Not all of them is reported rather than guessed past: a host that listed
// twenty commits of forty, a push that created the branch or rewrote it —
// where the commits listed are not what changed since the last deploy — or
// one that lists none at all. Those deploy whatever the watch paths say,
// because a deploy nobody needed costs a build, and one skipped that was
// needed costs a version nobody shipped.
func (p pushPayload) changedFiles() ([]string, bool) {
	n := len(p.Commits)
	switch {
	case n == 0, n >= githubCommitCap, p.Forced, p.Created:
		return nil, false
	case p.TotalCommitsCount != nil && *p.TotalCommitsCount != n:
		return nil, false
	case p.TotalCommits != nil && *p.TotalCommits != n:
		return nil, false
	}
	var files []string
	for _, c := range p.Commits {
		files = append(files, c.Added...)
		files = append(files, c.Removed...)
		files = append(files, c.Modified...)
	}
	return files, true
}

// DeliverPush acts on one delivery and returns what it did, in a sentence the
// Git host shows beside the delivery and the settings page shows as the last
// one. The error is for a delivery that was refused; one that was accepted and
// deliberately ignored — another branch, a tag — is not an error.
func (s *Service) DeliverPush(ctx context.Context, appID uuid.UUID, p Push) (string, error) {
	row, err := s.q.GetHookForDelivery(ctx, appID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrHookUnauthorized
	}
	if err != nil {
		return "", fmt.Errorf("app: read webhook: %w", err)
	}
	secret, err := s.keeper.Open(row.Secret)
	if err != nil {
		return "", fmt.Errorf("app: open webhook secret: %w", err)
	}
	if !pushSigned(secret, p) {
		return "", ErrHookUnauthorized
	}
	a := toApp(row.App)

	result, err := s.actOnPush(ctx, a, p)
	// Whether the app may deploy could not be checked: said on the app, and
	// the delivery fails, for the host to show and somebody to send again.
	unchecked := errors.Is(err, ErrAdmissionUnavailable)
	if unchecked {
		result = uncheckedPush
	} else if err != nil {
		return "", err
	}
	if recErr := s.q.RecordHookDelivery(ctx, dbgen.RecordHookDeliveryParams{
		AppID: a.ID, OwnerID: a.OwnerID, Result: result,
	}); recErr != nil {
		s.log.Warn("record webhook delivery", slog.String("app", a.Name),
			slog.String("error", recErr.Error()))
	}
	if unchecked {
		return "", ErrAdmissionUnavailable
	}
	return result, nil
}

// pushSigned checks a delivery against the secret, in constant time, in
// whichever form its host signs.
func pushSigned(secret string, p Push) bool {
	if p.Token != "" {
		return subtle.ConstantTimeCompare([]byte(p.Token), []byte(secret)) == 1
	}
	sig := strings.TrimPrefix(strings.TrimSpace(p.Signature), "sha256=")
	got, err := hex.DecodeString(sig)
	if err != nil || len(got) == 0 {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(p.Body)
	return hmac.Equal(got, mac.Sum(nil))
}

// actOnPush decides what an authenticated delivery means for the app.
func (s *Service) actOnPush(ctx context.Context, a App, p Push) (string, error) {
	switch strings.ToLower(strings.TrimSpace(p.Event)) {
	case "ping":
		// GitHub's test delivery when a hook is created. Answering it is how
		// the person setting it up learns the URL and secret are right.
		return "Webhook connected.", nil
	case "", "push", "push hook":
	default:
		return fmt.Sprintf("Ignored a %q event — only pushes deploy.", p.Event), nil
	}
	if a.Source != SourceGit {
		return "", ErrNotGitApp
	}

	var payload pushPayload
	if err := json.Unmarshal(p.Body, &payload); err != nil {
		return "", fmt.Errorf("app: read push payload: %w", err)
	}
	branch, isBranch := strings.CutPrefix(payload.Ref, "refs/heads/")
	switch {
	case !isBranch:
		return fmt.Sprintf("Ignored a push to %s — only branches deploy.", orUnknown(payload.Ref)), nil
	case branch != a.Repo.Ref():
		return fmt.Sprintf("Ignored a push to %s — this app builds %s.", branch, a.Repo.Ref()), nil
	case payload.Deleted || strings.Trim(payload.After, "0") == "":
		return fmt.Sprintf("Ignored the deletion of %s.", branch), nil
	}

	revision := shortRevision(payload.After)
	// Asked before the push is skipped, queued or admitted, so a refused one
	// leaves nothing in the app's history: it is ignored, with the reason,
	// as a push to another branch is. A queued push is asked again when its
	// turn comes.
	req := admitRequest(a, cmp.Or(p.via, AdmitPush))
	req.ActorKind, req.Revision = "webhook", revision
	ctx, err := s.askAdmission(ctx, req)
	if refusal, ok := isRefusal(err); ok {
		s.log.Info("push refused", slog.String("app", a.Name), slog.String("revision", revision))
		return refusedDelivery(refusal), nil
	} else if err != nil {
		return "", err
	}
	// Before the push is admitted, and before it is held behind a deploy in
	// flight: a push that changed nothing watched is not one to wait for.
	if len(a.WatchPaths) > 0 {
		if files, complete := payload.changedFiles(); complete && !watchedChange(a.WatchPaths, files) {
			return s.skipPush(ctx, a, revision)
		}
	}
	err = s.admitPush(ctx, a, revision)
	if errors.Is(err, ErrOperationInFlight) {
		// Built when the deploy in flight ends, rather than dropped: that build
		// may already have cloned the commit before this one.
		if markErr := s.q.MarkHookPending(ctx, dbgen.MarkHookPendingParams{
			AppID: a.ID, OwnerID: a.OwnerID, Revision: revision,
		}); markErr != nil {
			return "", fmt.Errorf("app: hold push behind the deploy in flight: %w", markErr)
		}
		return fmt.Sprintf("Queued %s — it deploys when the deploy in flight ends.", revision), nil
	}
	if err != nil {
		return "", err
	}
	s.log.Info("push admitted", slog.String("app", a.Name), slog.String("revision", revision))
	return fmt.Sprintf("Deploying %s.", revision), nil
}

// skippedPushMessage is what a skipped push's deployment says.
const skippedPushMessage = "No changed file matches the watch paths."

// skipPush records a push that changed none of the app's watch paths: a
// deployment that is skipped from the start, in the history where the deploy
// would have been, as Railway shows one.
func (s *Service) skipPush(ctx context.Context, a App, revision string) (string, error) {
	if _, err := s.q.CreateSkippedDeployment(ctx, dbgen.CreateSkippedDeploymentParams{
		OwnerID: a.OwnerID, AppID: a.ID, Image: a.Image,
		Revision: PushTriggerPrefix + revision, Message: skippedPushMessage,
	}); err != nil {
		return "", fmt.Errorf("app: record a skipped push: %w", err)
	}
	s.log.Info("push skipped", slog.String("app", a.Name), slog.String("revision", revision))
	return fmt.Sprintf("Skipped %s — no changed file matches the watch paths.", revision), nil
}

// admitPush admits a build of the app's branch, as a person's redeploy would.
// The build reads the branch as it is when it runs, which is this push or a
// later one — never an earlier one.
func (s *Service) admitPush(ctx context.Context, a App, revision string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("app: begin push admission: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	q := s.q.WithTx(tx)
	// Whatever was waiting is covered by this build too.
	if _, err := q.TakeHookPending(ctx, a.ID); err != nil {
		return fmt.Errorf("app: clear waiting push: %w", err)
	}
	if _, err := s.admitDeploymentTx(ctx, q, a.OwnerID, a,
		PushTriggerPrefix+revision, uuid.Nil, true, "webhook"); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("app: commit push admission: %w", err)
	}
	s.pushBackoff.cleared(a.ID)
	return nil
}

// pendingPushBatch is how many waiting pushes one pass admits.
const pendingPushBatch = 20

// admitPendingPushes admits pushes that arrived during a deploy which has
// since ended. Called from the admission loop, so it runs wherever deploys do.
func (s *Service) admitPendingPushes(ctx context.Context) error {
	rows, err := s.q.ListAdmissiblePushes(ctx, dbgen.ListAdmissiblePushesParams{
		HeldBack: s.pushBackoff.waiting(), ResultLimit: pendingPushBatch,
	})
	if err != nil {
		return fmt.Errorf("app: list waiting pushes: %w", err)
	}
	for _, row := range rows {
		a := toApp(row.App)
		err := s.guard.Each(ctx, "deploy admission", "the waiting push of "+ofTeam(a.Name, a.OwnerID), func() error {
			return s.admitPendingPush(ctx, a, row.PendingRevision)
		})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !errors.Is(err, guard.ErrHeldBack) {
			// Its own trouble: it waits, longer each time, and the pushes
			// behind it have their turn.
			s.pushBackoff.failed(a.ID)
			s.log.Warn("could not admit a waiting push", slog.String("app", a.Name),
				slog.String("error", err.Error()))
		}
	}
	return nil
}

// admitPendingPush admits, drops or leaves waiting one app's push.
func (s *Service) admitPendingPush(ctx context.Context, a App, revision string) error {
	// A push refused now is dropped, with the reason as the app's last
	// delivery: left queued it would be refused again every pass. One the
	// wrapper could not decide on waits, longer each time, so a hook that
	// is down is not asked about it twice a second.
	req := admitRequest(a, AdmitQueuedPush)
	req.ActorKind, req.Revision = "webhook", revision
	actx, err := s.askAdmission(ctx, req)
	if refusal, ok := isRefusal(err); ok {
		s.dropQueuedPush(ctx, a, revision, refusedDelivery(refusal))
		return nil
	} else if err != nil {
		s.pushBackoff.failed(a.ID)
		return nil
	}
	err = s.admitPush(actx, a, revision)
	switch {
	case errors.Is(err, ErrOperationInFlight):
		// Somebody deployed in between. Still waiting; next pass.
		return nil
	case err != nil:
		return err
	}
	result := fmt.Sprintf("Deploying %s, which waited for the deploy before it.", revision)
	if recErr := s.q.RecordHookDelivery(ctx, dbgen.RecordHookDeliveryParams{
		AppID: a.ID, OwnerID: a.OwnerID, Result: result,
	}); recErr != nil {
		s.log.Warn("record webhook delivery", slog.String("app", a.Name),
			slog.String("error", recErr.Error()))
	}
	s.log.Info("waiting push admitted", slog.String("app", a.Name),
		slog.String("revision", revision))
	return nil
}

func shortRevision(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func orUnknown(s string) string {
	if s == "" {
		return "an unnamed ref"
	}
	return s
}

// dropQueuedPush takes a refused push out of an app's slot without deploying
// it, and records why as the app's last delivery, in one write — only while
// the slot still holds that push: a newer one queued meanwhile is asked about
// in its turn.
func (s *Service) dropQueuedPush(ctx context.Context, a App, revision, result string) {
	n, err := s.q.DropHookPending(ctx, dbgen.DropHookPendingParams{
		AppID: a.ID, OwnerID: a.OwnerID, Revision: revision, Result: result,
	})
	if err != nil {
		s.log.Error("drop a refused queued push", slog.String("app", a.Name), slog.String("error", err.Error()))
		return
	}
	if n == 0 {
		return
	}
	s.log.Info("queued push refused", slog.String("app", a.Name), slog.String("revision", revision))
}

// pushBackoff is how long each app's queued push waits before it is tried
// again, after the wrapper could not decide on it or it could not be
// admitted: doubling from a few seconds to a few minutes, and forgotten once
// a push of the app is admitted.
type pushBackoff struct {
	mu   sync.Mutex
	next map[uuid.UUID]backoffState
}

type backoffState struct {
	until time.Time
	wait  time.Duration
}

const (
	backoffFirst = 5 * time.Second
	backoffMost  = 5 * time.Minute
)

// waiting is the apps whose push is not to be tried yet. One whose wait ended
// long ago and that has not failed since is forgotten: it was dropped, or its
// app deleted.
func (b *pushBackoff) waiting() []uuid.UUID {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	var apps []uuid.UUID
	for app, st := range b.next {
		switch {
		case now.Before(st.until):
			apps = append(apps, app)
		case now.Sub(st.until) > time.Hour:
			delete(b.next, app)
		}
	}
	return apps
}

func (b *pushBackoff) failed(app uuid.UUID) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.next == nil {
		b.next = map[uuid.UUID]backoffState{}
	}
	wait := min(max(b.next[app].wait*2, backoffFirst), backoffMost)
	b.next[app] = backoffState{until: time.Now().Add(wait), wait: wait}
}

func (b *pushBackoff) cleared(app uuid.UUID) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.next, app)
}
