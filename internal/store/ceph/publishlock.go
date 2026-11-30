package ceph

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// LockImageName is the dedicated image the publish lock is taken on.
//
// A DEDICATED IMAGE RATHER THAN A LOCK ON THE GOLDEN IMAGE ITSELF, because
// mapping an image takes an automatic exclusive-lock on it — measured: the head
// carries an `auto <id>` locker while mapped — so locking the thing being written
// collides with the write.
//
// THE SAME NAME THE BUILD SCRIPT USES, and that is the whole point. A Go import
// and a hand-run `build-guest-image.sh` write the same head image, so a lock
// either side takes alone excludes nothing. This is the interop surface between
// them and it is why the name is a constant rather than a parameter.
const LockImageName = ".publish-lock"

// StaleLockAfter is when a held publish lock stops being believed.
//
// BECAUSE A LEAKED LOCK IS OTHERWISE PERMANENT. An `rbd lock` is NOT a lease: it
// outlives the process that took it, and nothing reclaims it. A killed build, a
// systemd timeout or a power loss therefore leaves it held by a process that no
// longer exists — and since a refusal never breaks a lock, every later publish on
// every node refuses too, forever. The fleet then stops being rebuilt, and thirty
// days after a runner release it stops being sent jobs, which is precisely the
// outage this whole mechanism exists to prevent.
//
// Six hours matches the script's bound, deliberately: the two must agree, or
// whichever is more patient would refuse a lock the other had already broken and
// retaken.
const StaleLockAfter = 6 * time.Hour

// cookieAges parse timestamps only from the two cookie shapes Billet writes.
//
// THE SHAPE IS SHARED WITH THE BUILD SCRIPT, which reads it with the regex
// `-(?<t>[0-9]+)$`. Any cookie this package writes must end the same way or a
// script-side build could never age out a lock this side leaked — one direction
// of the interop would silently stop working, and only under the failure it
// exists to handle.
var cookieAges = []*regexp.Regexp{
	regexp.MustCompile(`^billet-import-.+-\d+-[0-9a-f]{16}-(\d+)$`),
	regexp.MustCompile(`^billet-build-.+-\d+-(\d+)$`),
}

func lockCookieTimestamp(cookie string) (string, bool) {
	for _, pattern := range cookieAges {
		if match := pattern.FindStringSubmatch(cookie); match != nil {
			return match[1], true
		}
	}

	return "", false
}

var errLockContended = errors.New("ceph: advisory lock is contended")

// errLockNotHeld is a release that found its cookie no longer holding the lock.
var errLockNotHeld = errors.New("the lock is no longer held by this cookie")

// lockContendedError identifies safe exclusion separately from Ceph failures.
type lockContendedError struct {
	message string
}

func (e lockContendedError) Error() string { return e.message }
func (e lockContendedError) Unwrap() error { return errLockContended }

// lockContendedf records a human-readable holder while retaining retry identity.
func lockContendedf(format string, args ...any) error {
	return lockContendedError{message: fmt.Sprintf(format, args...)}
}

// publishCookie is the identity a publisher takes the lock under.
//
// A NONCE, BECAUSE HOST AND PID AND SECOND ARE NOT A UNIQUE IDENTITY. Release
// finds its own lock by matching this string, so two publishers that generate the
// same one -- the same hostname on cloned images, the same pid in two pid
// namespaces, inside the same second -- would each find the OTHER's locker id and
// be able to remove the other's lock. That is the one thing a lock must not
// permit, and it costs eight random bytes to make impossible.
//
// THE TRAILING UNIX TIME IS THE INTEROP SURFACE and must stay last.
// build-guest-image.sh ages out a stale lock by reading it with `-(?<t>[0-9]+)$`,
// so a nonce appended AFTER the timestamp would make every lock this side takes
// unreclaimable by a shell build -- and only under the failure that mechanism
// exists to handle, which is the worst possible time to discover it.
func publishCookie(now time.Time) (string, error) {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "unknown"
	}

	var nonce [8]byte

	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("ceph: make a unique publish-lock identity: %w", err)
	}

	return fmt.Sprintf("billet-import-%s-%d-%s-%d",
		host, os.Getpid(), hex.EncodeToString(nonce[:]), now.UTC().Unix()), nil
}

// HeartbeatInterval is how often a holder proves it is still alive.
//
// The counter is written to the lock image's metadata rather than into the lock
// itself, because an rbd lock's id IS the cookie and cannot be updated: refreshing
// it would mean removing and re-adding, which opens exactly the window this is
// meant to close.
const HeartbeatInterval = 30 * time.Second

// HeartbeatObservation is how long a would-be breaker watches before concluding
// silence.
//
// SEVERAL INTERVALS, because one is a race: a holder that beat just before the
// first observation and is due to beat just after the second would look silent.
// This only runs on the break path, which by definition is already looking at a
// lock older than StaleLockAfter, so ninety seconds more costs nothing and buys
// certainty.
const HeartbeatObservation = 3 * HeartbeatInterval

// observationPolls is how many times through the observation window the holder is
// looked for again: every five seconds of the ninety.
const observationPolls = 18

// heartbeatObservation is how long this client watches before concluding silence.
//
// A METHOD SO A TEST CAN SHORTEN IT. Ninety seconds is right in production and
// unusable in a test suite, and a decision that is only ever exercised with the
// window stubbed out is one nobody has tested.
func (c *Client) heartbeatObservation() time.Duration {
	if c.observation > 0 {
		return c.observation
	}

	return HeartbeatObservation
}

// PublishLock is a held cluster-wide publish lock.
type PublishLock struct {
	client *Client
	cookie string
	image  string

	stop    context.CancelFunc
	stopped chan struct{}

	// removalSent says a release sent `lock rm` for this cookie, which may have
	// landed though its answer was lost: only then is a later absence a release.
	removalSent bool
}

// heartbeatKey is where a holder's liveness counter lives.
func heartbeatKey(cookie string) string { return "billet.heartbeat." + cookie }

// beat starts the goroutine that proves this holder is alive.
//
// ON A CONTEXT STRIPPED OF THE CALLER'S CANCELLATION, because the heartbeat has to
// outlive a deadline that expires mid-import: that is precisely the case where the
// holder is still writing and must not be declared dead. It stops when the lock is
// released, which is the only thing that should stop it.
func (l *PublishLock) beat(ctx context.Context) {
	beatCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))

	l.stop = cancel
	l.stopped = make(chan struct{})

	go func() {
		defer close(l.stopped)

		ticker := time.NewTicker(HeartbeatInterval)
		defer ticker.Stop()

		var counter uint64

		for {
			select {
			case <-beatCtx.Done():
				return
			case <-ticker.C:
				counter++

				// BEST EFFORT, AND SILENT. A failed beat is not a reason to abort an
				// import that is otherwise working; its only consequence is that a
				// breaker may fall back to the age bound, which is the behaviour that
				// existed before heartbeats at all.
				writeCtx, done := context.WithTimeout(beatCtx, l.client.wait)

				if _, beatErr := l.client.rbdCmd(writeCtx, false, "image-meta", "set", l.image,
					heartbeatKey(l.cookie), strconv.FormatUint(counter, 10)); beatErr != nil {
					// SILENT AND BEST EFFORT. A failed beat is not a reason to abort an
					// import that is otherwise working; its only consequence is that a
					// breaker falls back to the age bound, which is the behaviour that
					// existed before heartbeats at all.
					_ = beatErr
				}

				done()
			}
		}
	}()
}

// observeHeartbeat reads a holder's liveness counter.
func (c *Client) observeHeartbeat(ctx context.Context, image, cookie string) (heartbeat, error) {
	out, err := c.rbdCmd(ctx, false, "image-meta", "get", image, heartbeatKey(cookie))
	if err != nil {
		// ABSENT IS A VALID OBSERVATION, not an error: the build script writes no
		// counter at all, and its locks must still be judged.
		if isNoSuchFile(err) {
			return heartbeat{}, nil
		}

		return heartbeat{}, fmt.Errorf("ceph: could not observe whether %s is alive: %w", cookie, err)
	}

	value, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return heartbeat{}, fmt.Errorf("ceph: %s has an invalid heartbeat counter", cookie)
	}

	return heartbeat{counter: value, present: true}, nil
}

// TakePublishLock claims the right to write the golden image.
func (c *Client) TakePublishLock(ctx context.Context, now time.Time) (*PublishLock, error) {
	image := c.cfg.ImagePool + "/" + LockImageName
	cookie, err := publishCookie(now)
	if err != nil {
		return nil, err
	}

	return c.takeLock(ctx, image, cookie, now, StaleLockAfter)
}

// takeLock claims an advisory lock on one dedicated image.
//
// AN ADD WHOSE ANSWER WAS LOST MAY STILL LAND. A `lock add` killed at the rbd
// bound can be committed by the cluster afterwards, when this attempt has already
// read the locks, found none of its own and failed; nothing then owns the lock, it
// writes no heartbeat, and every caller waits for the stale bound. On 2026-10-03 a
// cache index held that way stopped every guest's Docker image store and cache
// work on the site for over ten minutes. So a cookie given up with its fate
// unknown is remembered, and a later attempt that finds it holding the lock
// removes it at once: the cookie carries a nonce, so it is nobody else's.
func (c *Client) takeLock(
	ctx context.Context,
	image, cookie string,
	now time.Time,
	staleAfter time.Duration,
) (*PublishLock, error) {
	uncertain := false
	lock, err := c.takeLockAttempt(ctx, image, cookie, now, staleAfter, &uncertain)
	if lock == nil && uncertain {
		c.abandon(image, cookie)
	}

	return lock, err
}

// abandonedFor is how long an abandoned cookie is remembered, past which the
// stale bound of either lock has long since recovered it.
const abandonedFor = StaleLockAfter

// abandonedLimit bounds the record. A cookie past it is not remembered and its
// lock, if Ceph holds it, waits for the stale bound as every lock once did.
const abandonedLimit = 64

func abandonKey(image, cookie string) string { return image + "\x00" + cookie }

// abandon records a cookie this process no longer claims and Ceph may hold.
func (c *Client) abandon(image, cookie string) {
	now := time.Now()
	kept := 0
	c.abandoned.Range(func(key, value any) bool {
		if at, ok := value.(time.Time); !ok || now.Sub(at) > abandonedFor {
			c.abandoned.Delete(key)
		} else {
			kept++
		}

		return true
	})
	if kept >= abandonedLimit {
		return
	}
	c.abandoned.Store(abandonKey(image, cookie), now)
}

func (c *Client) wasAbandoned(image, cookie string) bool {
	_, ok := c.abandoned.Load(abandonKey(image, cookie))

	return ok
}

// removeAbandoned takes away a lock held under a cookie this process abandoned,
// and always answers contention, so a waiter retries the add rather than failing.
func (c *Client) removeAbandoned(ctx context.Context, image string, holder lockEntry) error {
	_, err := c.rbdCmd(ctx, false, noBlocklist("lock", "rm", image, holder.ID, holder.Locker)...)
	if err == nil || exitedWith(err, 2) {
		c.abandoned.Delete(abandonKey(image, holder.ID))

		return lockContendedf("ceph: %s was held by %s, which this process abandoned without "+
			"knowing whether it was taken; it was removed and the lock is taken again", image, holder.ID)
	}

	return lockContendedf("ceph: %s is held by %s, which this process abandoned, and it could not "+
		"be removed yet: %v", image, holder.ID, err)
}

// uncertainAdd says a `lock add` failed without proving the lock was not taken:
// exit 16 is another holder and exit 2 an absent image, and anything else may
// have committed.
func uncertainAdd(err error) bool {
	return err != nil && !exitedWith(err, 16) && !exitedWith(err, 2)
}

func (c *Client) takeLockAttempt(
	ctx context.Context,
	image, cookie string,
	now time.Time,
	staleAfter time.Duration,
	uncertain *bool,
) (*PublishLock, error) {
	// CREATED IF ABSENT, AND A FAILURE HERE IS NOT FATAL. The ordinary case is that
	// it already exists, which `rbd create` reports as an error; distinguishing
	// that from a real failure is what `lock add` does a line later, and far more
	// reliably than reading create's prose.
	//
	// `layering` ALONE, because Ceph documents the `exclusive-lock` feature as
	// incompatible with these advisory lock commands — and the default feature set
	// includes it.
	//
	// ONLY UNTIL A `lock add` HAS PROVED IT EXISTS. Every waiter on the cache index
	// retries this every 250ms, and a create that can only fail is one of the three
	// rbd processes each retry used to start; under a restart's burst of attaches
	// those processes slowed the holder they were waiting on (2026-10-03).
	if _, known := c.lockImages.Load(image); !known {
		if _, createErr := c.rbdCmd(ctx, false, "create", image, "--size", "1",
			"--image-feature", "layering"); createErr != nil {
			// DELIBERATELY NOT RETURNED. The ordinary case is that the image already
			// exists, which rbd reports as a failure, and telling that apart from a
			// real one means reading its prose. The `lock add` on the next line answers
			// the same question definitively: if the image genuinely could not be
			// created, locking it fails too, and that failure is the one worth
			// reporting.
			_ = createErr
		}
	}

	_, addErr := c.rbdCmd(ctx, false, "lock", "add", image, cookie)
	*uncertain = uncertainAdd(addErr)
	switch {
	case addErr == nil, exitedWith(addErr, 16):
		c.lockImages.Store(image, struct{}{})
	case exitedWith(addErr, 2):
		c.lockImages.Delete(image)
	}
	if addErr == nil {
		lock := &PublishLock{client: c, cookie: cookie, image: image}
		lock.beat(ctx)

		return lock, nil
	}

	// SOMEBODY HOLDS IT. Whether that is a live build or a corpse is the only
	// question left, and it is answered from the cookie rather than from anything
	// about the process, because there is nothing here that can see the process.
	holder, age, ageKnown, found, err := c.heldLockAfterAdd(ctx, image, now, addErr)
	if err != nil {
		if !exitedWith(addErr, 16) {
			return nil, errors.Join(
				fmt.Errorf("ceph: could not take the advisory lock on %s: %w", image, addErr),
				err,
			)
		}

		return nil, err
	}

	if found && holder.ID == cookie {
		lock := &PublishLock{client: c, cookie: cookie, image: image}
		if err := lock.releaseCanceledAcquisition(ctx, addErr); err != nil {
			return nil, err
		}
		lock.beat(ctx)

		return lock, nil
	}
	if !exitedWith(addErr, 16) {
		return nil, fmt.Errorf("ceph: could not take the advisory lock on %s: %w", image, addErr)
	}
	if !found {
		// Taken and released between the two calls. Cache-index callers retry this
		// bounded race; golden-image publishers still report it and stand down.
		return nil, lockContendedf("ceph: the publish lock on %s could not be taken and is not held; "+
			"another publisher is contending for it right now", image)
	}
	if c.wasAbandoned(image, holder.ID) {
		return nil, c.removeAbandoned(ctx, image, holder)
	}
	if !ageKnown {
		return nil, fmt.Errorf("ceph: %s is held by %s and its age cannot be established; "+
			"this publisher is standing down rather than writing into the same image",
			image, holder.ID)
	}
	if age < staleAfter {
		return nil, lockContendedf("ceph: %s is held by %s and it is only %s old; "+
			"this publisher is standing down rather than writing into the same image",
			image, holder.ID, age.Round(time.Second))
	}

	// LIVENESS IS OBSERVED, NOT INFERRED FROM THE CLOCK.
	//
	// Age alone cannot tell an abandoned lock from a publish that is genuinely
	// taking a long time, or from an observer whose clock is ahead. The raw write
	// is deliberately unbounded and imports up to a terabyte, so a publish running
	// past the bound is not hypothetical -- and breaking a live holder's lock puts
	// two writers on one image, which is the one thing this exists to prevent.
	//
	// So the holder's counter is read twice, separated by a window. A counter that
	// MOVED is proof of life that needs no agreement about the time between the two
	// machines.
	before, err := c.observeHeartbeat(ctx, image, holder.ID)
	if err != nil {
		return nil, err
	}

	// A TIMER THAT IS STOPPED, not time.After, which holds its timer until it fires
	// however the select ends. Ninety seconds of leaked timer per contended publish
	// is small, and it is also exactly the kind of thing that is invisible until
	// something calls this in a loop.
	timer := time.NewTimer(c.heartbeatObservation())
	defer timer.Stop()

	// AND THE HOLDER IS LOOKED FOR THROUGH THE WINDOW: one that lets go during it frees
	// the lock for a waiter to take at once, rather than after the whole window, which
	// a capture waiting with its guest paused may not have.
	poll := time.NewTicker(max(c.heartbeatObservation()/observationPolls, time.Millisecond))
	defer poll.Stop()

observing:
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("ceph: gave up waiting to see whether %s is still alive: %w",
				holder.ID, ctx.Err())
		case <-poll.C:
			current, _, _, found, err := c.heldLock(ctx, image, now)
			if err == nil && (!found || current.ID != holder.ID || current.Locker != holder.Locker) {
				return nil, lockContendedf("ceph: %s was released while its holder was observed; "+
					"this publisher will retry rather than treating the race as a failure", image)
			}
		case <-timer.C:
			break observing
		}
	}

	after, err := c.observeHeartbeat(ctx, image, holder.ID)
	if err != nil {
		return nil, err
	}

	mayBreak, why := breakable(before, after, age, staleAfter)
	if !mayBreak {
		return nil, lockContendedf("ceph: %s is held by %s and %s; this publisher is standing down "+
			"rather than writing into the same image", image, holder.ID, why)
	}

	// OWNERSHIP IS REVALIDATED AFTER THE OBSERVATION WINDOW. A live holder can
	// finish during those ninety seconds; trying to remove its now-absent lock
	// turns successful serialization into a terminal error, while removing a
	// replacement would violate the exclusion this function exists to provide.
	current, currentAge, currentAgeKnown, currentFound, err := c.heldLock(ctx, image, now)
	if err != nil {
		return nil, err
	}
	if !currentFound {
		return nil, lockContendedf("ceph: %s was released while its holder was observed; "+
			"this publisher will retry rather than treating the race as a failure", image)
	}
	if current.ID != holder.ID || current.Locker != holder.Locker {
		if !currentAgeKnown {
			return nil, fmt.Errorf("ceph: %s changed holders while %s was observed and is now held by %s "+
				"whose age cannot be established; this publisher is standing down",
				image, holder.ID, current.ID)
		}

		return nil, lockContendedf("ceph: %s changed holders while %s was observed and is now held by %s "+
			"whose lock is %s old; this publisher is standing down",
			image, holder.ID, current.ID, currentAge.Round(time.Second))
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("lock", "rm", image, holder.ID, holder.Locker)...); err != nil {
		if exitedWith(err, 2) {
			return nil, lockContendedf("ceph: %s was released while its holder was being removed; "+
				"this publisher will retry rather than treating the race as a failure", image)
		}

		return nil, fmt.Errorf("ceph: %s has been held by %s for %s and showed no sign of life, "+
			"and it could not be broken: %w", image, holder.ID, age.Round(time.Second), err)
	}

	if _, addErr := c.rbdCmd(ctx, false, "lock", "add", image, cookie); addErr != nil {
		*uncertain = uncertainAdd(addErr)
		replacement, replacementAge, replacementAgeKnown, replacementFound, readErr :=
			c.heldLockAfterAdd(ctx, image, now, addErr)
		if readErr != nil {
			return nil, errors.Join(
				fmt.Errorf("ceph: %s was broken after %s but could not then be taken: %w",
					image, age.Round(time.Second), addErr),
				readErr,
			)
		}
		// The command may have committed before its response was lost. This process
		// can continue only when the listing names its exact nonce-bearing cookie.
		ownsLock := replacementFound && replacement.ID == cookie
		if ownsLock {
			lock := &PublishLock{client: c, cookie: cookie, image: image}
			if err := lock.releaseCanceledAcquisition(ctx, addErr); err != nil {
				return nil, err
			}
		}
		if !ownsLock {
			switch {
			case !exitedWith(addErr, 16):
				return nil, fmt.Errorf("ceph: %s was broken after %s but could not then be taken: %w",
					image, age.Round(time.Second), addErr)
			case !replacementFound:
				return nil, lockContendedf("ceph: %s was broken after %s, but the publisher that won "+
					"the reacquisition race already released it; this publisher will retry",
					image, age.Round(time.Second))
			case !replacementAgeKnown:
				return nil, fmt.Errorf("ceph: %s was broken after %s, then was taken by %s "+
					"whose age cannot be established; this publisher is standing down",
					image, age.Round(time.Second), replacement.ID)
			default:
				return nil, lockContendedf("ceph: %s was broken after %s, then was taken by %s "+
					"whose lock is %s old; this publisher is standing down",
					image, age.Round(time.Second), replacement.ID, replacementAge.Round(time.Second))
			}
		}
	}

	// THE BROKEN HOLDER'S COUNTER IS REMOVED, so a future breaker does not read a
	// dead publisher's number and mistake it for this one's. Best effort: failing
	// to tidy it costs one fallback to the age bound, not correctness.
	if _, rmErr := c.rbdCmd(ctx, false, "image-meta", "remove", image,
		heartbeatKey(holder.ID)); rmErr != nil {
		_ = rmErr
	}

	lock := &PublishLock{client: c, cookie: cookie, image: image}
	lock.beat(ctx)

	return lock, nil
}

// heldLockAfterAdd resolves an add whose result may have been lost after Ceph
// committed it. The command's context may already be expired, so ownership is
// read through a fresh bound that cannot abandon Billet's persistent lock.
func (c *Client) heldLockAfterAdd(
	ctx context.Context,
	image string,
	now time.Time,
	addErr error,
) (lockEntry, time.Duration, bool, bool, error) {
	// Exit 16 definitively means another lock excluded this command, so there is
	// no possible custody to recover and caller cancellation remains authoritative.
	if exitedWith(addErr, 16) {
		return c.heldLock(ctx, image, now)
	}

	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.wait)
	defer cancel()

	return c.heldLock(readCtx, image, now)
}

// releaseCanceledAcquisition gives back an ambiguously acknowledged lock when
// its caller can no longer accept custody of it.
func (l *PublishLock) releaseCanceledAcquisition(ctx context.Context, addErr error) error {
	if ctx.Err() == nil {
		return nil
	}

	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), l.client.wait)
	defer cancel()

	return errors.Join(
		fmt.Errorf("ceph: the advisory lock on %s may have been taken before the response failed: %w",
			l.image, addErr),
		fmt.Errorf("ceph: its caller can no longer accept custody: %w", ctx.Err()),
		l.Release(releaseCtx),
	)
}

// lockEntry is the half of `rbd lock ls --format json` this needs.
type lockEntry struct {
	ID     string `json:"id"`
	Locker string `json:"locker"`
}

// heldLock reports who holds the lock and for how long.
func (c *Client) heldLock(
	ctx context.Context,
	image string,
	now time.Time,
) (lockEntry, time.Duration, bool, bool, error) {
	out, err := c.rbdCmd(ctx, true, "lock", "ls", image)
	if err != nil {
		return lockEntry{}, 0, false, false, fmt.Errorf("ceph: could not read who holds %s: %w", image, err)
	}

	var held []lockEntry
	if err := json.Unmarshal(out, &held); err != nil {
		return lockEntry{}, 0, false, false, fmt.Errorf("ceph: %s did not list the lockers of %s as json; "+
			"is it the rbd command?", c.bin, image)
	}

	if len(held) == 0 {
		return lockEntry{}, 0, false, false, nil
	}

	timestamp, knownCookie := lockCookieTimestamp(held[0].ID)
	if !knownCookie {
		return held[0], 0, false, true, nil
	}

	seconds, parseErr := strconv.ParseInt(timestamp, 10, 64)
	if parseErr != nil {
		// AN UNKNOWN AGE, NOT A PARSE ERROR. A version-shaped cookie whose timestamp
		// does not fit an int64 is still a real holder, but it cannot be proved stale.
		// The caller fails closed rather than breaking a lock whose age is unknown.
		return held[0], 0, false, true, nil //nolint:nilerr // an unreadable timestamp deliberately makes age unknown
	}

	age := now.UTC().Sub(time.Unix(seconds, 0).UTC())

	// A COOKIE FROM THE FUTURE IS NOT STALE. Clocks disagree across a cluster, and
	// a negative age passed through the comparison below unchanged would read as
	// "not yet stale" — which is the safe answer, but only by accident. Clamping
	// says so on purpose.
	if age < 0 {
		age = 0
	}

	return held[0], age, true, true, nil
}

// Release gives the publish lock back.
//
// NOT AUTOMATIC, AND NOT A LEASE. Nothing reclaims this if the process dies; that
// is what StaleLockAfter is for. Callers defer it.
func (l *PublishLock) Release(ctx context.Context) error {
	if l == nil {
		return nil
	}

	// THE HEARTBEAT STOPS FIRST AND IS WAITED FOR. Releasing while a beat is in
	// flight would leave the counter behind after the key was removed, and the next
	// holder's breaker would then read a number belonging to nobody.
	if l.stop != nil {
		l.stop()
		<-l.stopped
		l.stop = nil
	}

	// Best effort, for the reason above: a counter left behind makes the next
	// breaker fall back to age, which is what it did before heartbeats existed.
	if _, rmErr := l.client.rbdCmd(ctx, false, "image-meta", "remove", l.image,
		heartbeatKey(l.cookie)); rmErr != nil {
		_ = rmErr
	}

	// THE LOCKER IS READ BACK RATHER THAN REMEMBERED. `rbd lock rm` takes both the
	// cookie AND the locker's client id, and this process does not otherwise know
	// its own client id — it is assigned by the cluster per connection.
	//
	// A RELEASE THAT CANNOT FINISH ABANDONS THE COOKIE, because the heartbeat has
	// already stopped: left alone, the lock would sit unclaimed until the stale
	// bound, and this process's next attempt removes it instead.
	out, err := l.client.rbdCmd(ctx, true, "lock", "ls", l.image)
	if err != nil {
		l.client.abandon(l.image, l.cookie)

		return fmt.Errorf("ceph: could not read %s to release it: %w", l.image, err)
	}

	var held []lockEntry
	if err := json.Unmarshal(out, &held); err != nil {
		l.client.abandon(l.image, l.cookie)

		return fmt.Errorf("ceph: %s did not list the lockers of %s as json", l.client.bin, l.image)
	}

	for _, entry := range held {
		if entry.ID != l.cookie {
			continue
		}

		l.removalSent = true

		if _, err := l.client.rbdCmd(ctx, false, noBlocklist("lock", "rm", l.image,
			entry.ID, entry.Locker)...); err != nil {
			l.client.abandon(l.image, l.cookie)

			return fmt.Errorf("ceph: could not release %s: %w", l.image, err)
		}

		return nil
	}

	// SOMEBODY ELSE'S LOCK IS NOT RELEASED. If this cookie is no longer there, the
	// lock was broken as stale and retaken by another publisher — and removing
	// whatever is there now would hand a second writer the image while the first
	// is still writing, which is the exact corruption this whole mechanism exists
	// to prevent. Reported rather than silently accepted, because it means this
	// publisher was running for longer than anybody believed.
	return fmt.Errorf("ceph: %w: %s is no longer held as %s; it was broken as stale and retaken "+
		"while this publish was still running", errLockNotHeld, l.image, l.cookie)
}
