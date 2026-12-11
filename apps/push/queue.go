package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// NOTE: a rollout runs up to 4 pods, 2 draining beside 2 new, and 4×5 fits the 25 connections PgDog leaves free
	databaseConnections = 5
	// NOTE: two full jobs fill the send slots, so more workers only speed up small jobs. A job uses a
	// connection only briefly to claim, read its devices, heartbeat, and finish, never across its sends, so
	// the workers can far outnumber the connections LISTEN leaves them and the API
	jobWorkers       = 32
	jobLease         = 30 * time.Second
	databaseTimeout  = 5 * time.Second
	recipientsPerJob = 500
	sendConcurrency  = 1000
	maxAttempts      = 5
	// NOTE: a later retry would deliver a stale alert, so the send fails instead
	maxRetryDelay = 8 * time.Minute
	// NOTE: a failed connection retries over 2.5 minutes, so a short network outage doesn't drop the send
	transportBackoff = 10 * time.Second
)

var errPermanent = errors.New("permanent job error")

type notification struct {
	App      string          `json:"app"`
	UserIDs  []string        `json:"user_ids,omitempty"`
	Tokens   []string        `json:"tokens,omitempty"`
	PushType string          `json:"push_type"`
	APNs     json.RawMessage `json:"apns,omitempty"`
	FCM      json.RawMessage `json:"fcm,omitempty"`
	SendAt   time.Time       `json:"send_at,omitzero"`
	Attempt  int             `json:"attempt,omitempty"`
}

// device is a registration; UpdatedAt is its version, so pruning never deletes a later registration of the token.
type device struct {
	Token, Platform, APNsEnvironment string
	UpdatedAt                        time.Time
}

// sender delivers a notification to one device through its platform's provider.
type sender interface {
	send(ctx context.Context, device device, job notification) result
}

type outcome int

const (
	delivered outcome = iota
	unregistered
	invalidArgument
	retryable
	failed
)

type result struct {
	outcome outcome
	reason  string
	// backoff is the first retry's delay, doubled on each later one; retryAfter is the provider's own delay
	backoff, retryAfter time.Duration
}

type pushJob struct {
	id             int64
	notificationID string
	payload        json.RawMessage
	attempt        int
	completed      atomic.Bool
}

// claimedJob is a job whose lease a worker holds, with the results of its sends.
type claimedJob struct {
	notification
	notificationID string
	devices        int

	mutex        sync.Mutex
	delivered    int
	fcmDelivered bool
	unregistered []device
	invalidFCM   []device
	retries      map[time.Duration][]string
	unsentTokens []string
	failures     map[string]int
}

func enqueuePushJob(ctx context.Context, tx pgx.Tx, notificationID string, payload notification, runAt time.Time) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var availableAt *time.Time
	if !runAt.IsZero() {
		availableAt = &runAt
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO push_jobs (notification_id, payload, available_at)
		VALUES ($1, $2, coalesce($3, now()))
		RETURNING pg_notify('push_jobs', '')`,
		notificationID, data, availableAt,
	)
	return err
}

func (service *service) cancelPushGroup(ctx context.Context, notificationID string) (int64, error) {
	tx, err := service.database.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for {
		var lockedIDs []int64
		err := tx.QueryRow(ctx, `
			SELECT coalesce(array_agg(id), '{}') FROM (
				SELECT id FROM push_jobs WHERE notification_id = $1 ORDER BY id FOR UPDATE
			) AS jobs`, notificationID).Scan(&lockedIDs)
		if err != nil {
			return 0, err
		}
		var more bool
		err = tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM push_jobs WHERE notification_id = $1 AND id <> ALL($2))`,
			notificationID, lockedIDs).Scan(&more)
		if err != nil {
			return 0, err
		}
		if !more {
			break
		}
	}
	var cancelled int64
	err = tx.QueryRow(ctx, `
		WITH locked AS (
			SELECT id, state, available_at, cancelled FROM push_jobs
			WHERE notification_id = $1 ORDER BY id FOR UPDATE
		), deleted AS (
			DELETE FROM push_jobs jobs USING locked
			WHERE jobs.id = locked.id AND (locked.state = 'queued' OR locked.state = 'running' AND locked.available_at <= now())
			RETURNING 1
		), marked AS (
			UPDATE push_jobs jobs SET cancelled = true FROM locked
			WHERE jobs.id = locked.id AND locked.state = 'running' AND locked.available_at > now() AND NOT locked.cancelled
			RETURNING 1
		)
		SELECT (SELECT count(*) FROM deleted) + (SELECT count(*) FROM marked)`, notificationID).Scan(&cancelled)
	if err != nil {
		return 0, err
	}
	return cancelled, tx.Commit(ctx)
}

func (service *service) runWorkers(ctx context.Context) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	listener, err := service.database.Acquire(ctx)
	if err != nil {
		return err
	}
	// NOTE: closed before release, so the pool replaces it instead of handing out a listening connection
	defer func() {
		_ = listener.Conn().Close(context.WithoutCancel(ctx))
		listener.Release()
	}()
	if _, err := listener.Exec(ctx, `LISTEN "push_jobs"`); err != nil {
		return err
	}

	wake := make(chan struct{}, jobWorkers)
	var group sync.WaitGroup
	for range jobWorkers {
		group.Go(func() {
			if err := service.work(ctx, wake); err != nil {
				cancel(err)
			}
		})
	}
	for ctx.Err() == nil {
		if _, err := listener.Conn().WaitForNotification(ctx); err != nil {
			cancel(err)
			break
		}
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	group.Wait()
	return context.Cause(ctx)
}

func (service *service) work(ctx context.Context, wake chan struct{}) error {
	for ctx.Err() == nil {
		job, err := service.claimJob(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			var seconds float64
			if err := service.database.QueryRow(ctx, `
				SELECT coalesce(
					greatest(0.1, extract(epoch FROM least(min(available_at), now() + make_interval(secs => $1)) - now())),
					$1
				)::double precision
				FROM push_jobs`, jobLease.Seconds()).Scan(&seconds); err != nil {
				return err
			}
			timer := time.NewTimer(time.Duration(seconds * float64(time.Second)))
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-wake:
				timer.Stop()
			case <-timer.C:
			}
			continue
		}
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			if err := service.releaseJob(context.WithoutCancel(ctx), job); err != nil {
				return err
			}
			return ctx.Err()
		}
		// NOTE: Postgres folds a transaction's NOTIFYs into one, so pass the wake on in case more jobs are due
		select {
		case wake <- struct{}{}:
		default:
		}
		if err := service.runJob(ctx, job); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (service *service) claimJob(ctx context.Context) (*pushJob, error) {
	// NOTE: a claim cancelled mid-query can still commit, so it outlives ctx and a post-shutdown claim is released
	claimContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), jobLease)
	defer cancel()
	job := &pushJob{}
	err := service.database.QueryRow(claimContext, `
		WITH expired AS (
			SELECT id FROM push_jobs
			WHERE state = 'running' AND available_at <= now() AND (cancelled OR attempts >= $1)
			FOR UPDATE SKIP LOCKED
		), pruned AS (
			DELETE FROM push_jobs WHERE id IN (SELECT id FROM expired)
		), next AS (
			SELECT id FROM push_jobs
			WHERE available_at <= now() AND attempts < $1 AND NOT cancelled
			ORDER BY available_at
			LIMIT 1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE push_jobs SET state = 'running', attempts = attempts + 1,
		  available_at = now() + make_interval(secs => $2)
		FROM next WHERE push_jobs.id = next.id
		RETURNING push_jobs.id, push_jobs.notification_id, push_jobs.payload, push_jobs.attempts`,
		maxAttempts, jobLease.Seconds(),
	).Scan(&job.id, &job.notificationID, &job.payload, &job.attempt)
	return job, err
}

func (service *service) runJob(ctx context.Context, job *pushJob) error {
	handlerContext, cancel := context.WithCancel(ctx)
	defer cancel()
	handled := make(chan error, 1)
	go func() { handled <- service.deliver(handlerContext, job) }()
	heartbeat := time.NewTicker(jobLease / 3)
	defer heartbeat.Stop()
	for {
		select {
		case <-heartbeat.C:
			if job.completed.Load() {
				heartbeat.Stop()
				continue
			}
			extendContext, cancelExtend := context.WithTimeout(context.WithoutCancel(ctx), jobLease)
			tag, err := service.database.Exec(extendContext, `
				UPDATE push_jobs SET available_at = now() + make_interval(secs => $3)
				WHERE id = $1 AND attempts = $2 AND state = 'running'`,
				job.id, job.attempt, jobLease.Seconds(),
			)
			cancelExtend()
			if (err != nil || tag.RowsAffected() == 0) && !job.completed.Load() {
				slog.Warn("lease lost while running", "job", job.id, "attempt", job.attempt, "error", err)
				heartbeat.Stop()
				cancel()
			}
		case err := <-handled:
			if err == nil && job.completed.Load() {
				return nil
			}
			return service.failJob(context.WithoutCancel(ctx), job, err)
		}
	}
}

func (service *service) releaseJob(ctx context.Context, job *pushJob) error {
	ctx, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	_, err := service.database.Exec(ctx, `
		WITH deleted AS (
			DELETE FROM push_jobs WHERE id = $1 AND attempts = $2 AND state = 'running' AND cancelled
			RETURNING 1
		), released AS (
			UPDATE push_jobs SET state = 'queued', attempts = attempts - 1, available_at = now()
			WHERE id = $1 AND attempts = $2 AND state = 'running' AND NOT cancelled
			RETURNING pg_notify('push_jobs', '')
		)
		SELECT (SELECT count(*) FROM deleted) + (SELECT count(*) FROM released)`,
		job.id, job.attempt,
	)
	return err
}

func (service *service) failJob(ctx context.Context, job *pushJob, jobErr error) error {
	ctx, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	if jobErr == nil || errors.Is(jobErr, errPermanent) || job.attempt >= maxAttempts {
		if jobErr != nil {
			slog.Error("dropped push job", "job", job.id, "attempt", job.attempt, "error", jobErr)
		}
		_, err := service.database.Exec(ctx, `DELETE FROM push_jobs WHERE id = $1 AND attempts = $2 AND state = 'running'`, job.id, job.attempt)
		return err
	}
	backoff := time.Second << min(job.attempt-1, 12)
	var affected int64
	err := service.database.QueryRow(ctx, `
		WITH deleted AS (
			DELETE FROM push_jobs WHERE id = $1 AND attempts = $2 AND state = 'running' AND cancelled
			RETURNING 1
		), retried AS (
			UPDATE push_jobs SET state = 'queued', available_at = now() + make_interval(secs => $3)
			WHERE id = $1 AND attempts = $2 AND state = 'running' AND NOT cancelled
			RETURNING pg_notify('push_jobs', '')
		)
		SELECT (SELECT count(*) FROM deleted) + (SELECT count(*) FROM retried)`,
		job.id, job.attempt, backoff.Seconds(),
	).Scan(&affected)
	if err != nil {
		return err
	}
	if affected == 0 {
		slog.Warn("lease lost before retry", "job", job.id, "attempt", job.attempt)
	}
	return nil
}

// enqueue stores the notification as jobs of at most recipientsPerJob recipients, so a fan-out
// spreads across every worker.
func (service *service) enqueue(ctx context.Context, request notification) (int64, error) {
	var jobs []notification
	// NOTE: a recipient repeated in two jobs would get it twice
	slices.Sort(request.UserIDs)
	slices.Sort(request.Tokens)
	for userIDs := range slices.Chunk(slices.Compact(request.UserIDs), recipientsPerJob) {
		job := request
		job.UserIDs, job.Tokens = userIDs, nil
		jobs = append(jobs, job)
	}
	for tokens := range slices.Chunk(slices.Compact(request.Tokens), recipientsPerJob) {
		job := request
		job.UserIDs, job.Tokens = nil, tokens
		jobs = append(jobs, job)
	}

	transaction, err := service.database.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	var id int64
	if err := transaction.QueryRow(ctx, `SELECT nextval('push_notification_ids')`).Scan(&id); err != nil {
		return 0, err
	}
	notificationID := strconv.FormatInt(id, 10)
	for _, job := range jobs {
		if err := enqueuePushJob(ctx, transaction, notificationID, job, request.SendAt); err != nil {
			return 0, err
		}
	}
	return id, transaction.Commit(ctx)
}

// deliver sends a job to its devices, then removes unregistered tokens, requeues unsent and
// retryable sends, and completes the job in one transaction, so a worker that dies before the
// commit leaves the whole job to another one once its lease runs out.
func (service *service) deliver(ctx context.Context, queued *pushJob) error {
	startedAt := time.Now()
	job := &claimedJob{
		notificationID: queued.notificationID,
		retries:        map[time.Duration][]string{},
		failures:       map[string]int{},
	}
	if err := json.Unmarshal(queued.payload, &job.notification); err != nil {
		return errors.Join(errPermanent, err)
	}
	devices, err := service.findDevices(context.WithoutCancel(ctx), job)
	if err != nil {
		slog.Error("find devices", "error", err)
		return err
	}
	var sends sync.WaitGroup
	service.send(ctx, &sends, job, devices)
	sends.Wait()
	if err := service.finish(context.WithoutCancel(ctx), queued, job); err != nil {
		slog.Error("finish job", "error", err)
		return err
	}
	retrying := 0
	for _, tokens := range job.retries {
		retrying += len(tokens)
	}
	slog.Info("delivered job",
		"app", job.App, "push_type", job.PushType, "attempt", job.Attempt, "devices", job.devices,
		"delivered", job.delivered, "unregistered", len(job.unregistered), "retrying", retrying,
		"requeued", len(job.unsentTokens), "failures", job.failures, "duration", time.Since(startedAt).String(),
	)
	return nil
}

// findDevices reads the job's devices.
func (service *service) findDevices(ctx context.Context, job *claimedJob) ([]device, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	kind := "device"
	if job.PushType == "liveactivity" {
		kind = "liveactivity"
	}
	rows, _ := service.database.Query(ctx,
		`SELECT token, platform, apns_environment, updated_at FROM push_devices
		WHERE app = $1 AND kind = $2 AND ($3::text[] IS NULL OR user_id = ANY($3)) AND ($4::text[] IS NULL OR token = ANY($4))`,
		job.App, kind, job.UserIDs, job.Tokens,
	)
	return pgx.CollectRows(rows, pgx.RowToStructByPos[device])
}

// send starts a send to every device the job has a payload for. Once ctx is done, because the
// replica is stopping or the lease was lost, it starts no more and leaves the rest to be requeued,
// so a stopping replica finishes the job before it's killed instead of leaving all of it to be sent again.
func (service *service) send(ctx context.Context, sends *sync.WaitGroup, job *claimedJob, devices []device) {
	job.devices = len(devices)
	for index, device := range devices {
		if (device.Platform == "ios" && job.APNs == nil) || (device.Platform == "android" && job.FCM == nil) {
			continue
		}
		// NOTE: checked first, since select picks at random once a send slot is free too
		if ctx.Err() == nil {
			select {
			case service.sends <- struct{}{}:
				sends.Go(func() {
					defer func() { <-service.sends }()
					job.record(device, service.senders[device.Platform].send(context.WithoutCancel(ctx), device, job.notification))
				})
				continue
			case <-ctx.Done():
			}
		}
		for _, unsent := range devices[index:] {
			if (unsent.Platform == "ios" && job.APNs == nil) || (unsent.Platform == "android" && job.FCM == nil) {
				continue
			}
			job.unsentTokens = append(job.unsentTokens, unsent.Token)
		}
		return
	}
}

func (job *claimedJob) record(device device, result result) {
	job.mutex.Lock()
	defer job.mutex.Unlock()
	switch result.outcome {
	case delivered:
		job.delivered++
		job.fcmDelivered = job.fcmDelivered || device.Platform == "android"
	case unregistered:
		job.unregistered = append(job.unregistered, device)
	case invalidArgument:
		job.invalidFCM = append(job.invalidFCM, device)
	case retryable:
		retryDelay := max(max(result.backoff, time.Second)<<job.Attempt, result.retryAfter)
		// NOTE: a send whose own retry would come too late fails alone instead of dropping the job's other retries
		if job.Attempt+1 < maxAttempts && retryDelay <= maxRetryDelay {
			// NOTE: bucket to whole seconds so tokens with distinct delays don't share one slow Retry-After
			bucket := max(retryDelay.Round(time.Second), time.Second)
			job.retries[bucket] = append(job.retries[bucket], device.Token)
		}
	case failed:
	}
	if result.outcome != delivered {
		job.failures[result.reason]++
	}
}

// finish removes unregistered tokens, requeues unsent and retryable sends, and completes the job in one transaction.
func (service *service) finish(ctx context.Context, queued *pushJob, job *claimedJob) error {
	ctx, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	transaction, err := service.database.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = transaction.Rollback(ctx) }()

	// NOTE: another token taking the same FCM message proves the message valid, so the token is not
	if job.fcmDelivered {
		job.unregistered = append(job.unregistered, job.invalidFCM...)
	}
	if len(job.unregistered) > 0 {
		tokens, versions := make([]string, len(job.unregistered)), make([]time.Time, len(job.unregistered))
		for index, device := range job.unregistered {
			tokens[index], versions[index] = device.Token, device.UpdatedAt
		}
		if _, err := transaction.Exec(ctx, `DELETE FROM push_devices USING unnest($1::text[], $2::timestamptz[]) AS pruned (token, updated_at)
			WHERE push_devices.token = pruned.token AND push_devices.updated_at = pruned.updated_at`, tokens, versions); err != nil {
			return err
		}
	}
	requeue := func(runAt time.Time, attempt int, tokens []string) error {
		// NOTE: a job's users can have more devices than a job holds, and a smaller job spreads across workers
		for chunk := range slices.Chunk(tokens, recipientsPerJob) {
			// NOTE: keeps the user IDs, so a token registered to another user meanwhile isn't sent
			next := job.notification
			next.Tokens, next.Attempt = chunk, attempt
			if err := enqueuePushJob(ctx, transaction, job.notificationID, next, runAt); err != nil {
				return err
			}
		}
		return nil
	}
	if err := requeue(time.Time{}, job.Attempt, job.unsentTokens); err != nil {
		return err
	}
	if len(job.retries) > 0 {
		// NOTE: the queue compares run times with the database's clock, not this pod's
		var databaseNow time.Time
		if err := transaction.QueryRow(ctx, `SELECT now()`).Scan(&databaseNow); err != nil {
			return err
		}
		for _, delay := range slices.Sorted(maps.Keys(job.retries)) {
			if err := requeue(databaseNow.Add(delay), job.Attempt+1, job.retries[delay]); err != nil {
				return err
			}
		}
	}

	// NOTE: a failure returns the error, so the queue retries the whole job with backoff instead of losing its retries
	tag, err := transaction.Exec(ctx, `DELETE FROM push_jobs WHERE id = $1 AND attempts = $2 AND state = 'running'`, queued.id, queued.attempt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("lost the lease before finishing")
	}
	queued.completed.Store(true)
	if err := transaction.Commit(ctx); err != nil {
		queued.completed.Store(false)
		return err
	}
	return nil
}
