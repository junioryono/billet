-- Applications' events, their webhooks and what each webhook is owed (migration 121,
-- #1028). Nothing here is a credential in the clear: a webhook's address and secrets are
-- sealed before they are written.

-- name: NextApplicationEventSeq :one
-- Takes a standing application's next event number, in the transaction that records the
-- event: no row for an application removed or never registered, which is told nothing.
UPDATE applications
   SET event_seq = event_seq + 1
 WHERE application_id = @application_id AND removed_at = ''
RETURNING event_seq;

-- name: InsertApplicationEvent :exec
INSERT INTO application_event_log (id, application_id, seq, event_type, at, payload)
VALUES (@id, @application_id, @seq, @event_type, @at, @payload);

-- name: ListApplicationEventsAfter :many
-- One application's events after a place in its stream, in order, bounded: the pull
-- stream's page.
SELECT seq, id, event_type, at, payload
  FROM application_event_log
 WHERE application_id = @application_id AND seq > CAST(@after AS BIGINT)
 ORDER BY seq
 LIMIT CAST(@max_rows AS BIGINT);

-- name: GiveUpApplicationWebhookDeliveriesBefore :execrows
-- Gives up on every delivery still owed whose event was told before @before: what its
-- webhook could not be sent while its event was kept, so an event is never kept for ever
-- for a webhook that never opens. It counts no try.
UPDATE application_webhook_deliveries
   SET state = 'failed', last_error = @last_error, settled_at = @settled_at
 WHERE state = 'pending' AND created_at < CAST(@before AS TEXT);

-- name: DeleteApplicationEventsBefore :execrows
-- Forgets the events older than @before whose delivery is not still owed.
DELETE FROM application_event_log
 WHERE at < CAST(@before AS TEXT)
   AND NOT EXISTS (SELECT 1 FROM application_webhook_deliveries d
                    WHERE d.event_id = application_event_log.id AND d.state = 'pending');

-- name: ReadApplicationWebhook :one
SELECT application_id, version, data_key_id, sealed_url, sealed_secret, sealed_prior_secret, prior_until,
       created_at, created_by, changed_at, changed_by
  FROM application_webhooks
 WHERE application_id = @application_id;

-- name: CountApplicationWebhooks :one
-- Whether an application has a webhook: what an event's transaction asks before it owes
-- one a delivery.
SELECT CAST(COUNT(*) AS BIGINT) FROM application_webhooks WHERE application_id = @application_id;

-- name: InsertApplicationWebhook :exec
INSERT INTO application_webhooks (application_id, version, data_key_id, sealed_url, sealed_secret,
                                  sealed_prior_secret, prior_until, created_at, created_by, changed_at,
                                  changed_by)
VALUES (@application_id, @version, @data_key_id, @sealed_url, @sealed_secret, @sealed_prior_secret,
        @prior_until, @created_at, @created_by, @changed_at, @changed_by);

-- name: UpdateApplicationWebhook :execrows
-- Replaces a webhook's sealed values, fenced on the version they were prepared from and
-- the data key they were sealed under: no row is a webhook that moved meanwhile.
UPDATE application_webhooks
   SET version = @version, sealed_url = @sealed_url, sealed_secret = @sealed_secret,
       sealed_prior_secret = @sealed_prior_secret, prior_until = @prior_until, changed_at = @changed_at,
       changed_by = @changed_by
 WHERE application_id = @application_id AND version = @prior_version AND data_key_id = @data_key_id;

-- name: DeleteApplicationWebhook :execrows
DELETE FROM application_webhooks WHERE application_id = @application_id;

-- name: InsertApplicationWebhookDelivery :exec
-- Owes an event's delivery, due at @next_at or, while its webhook's destination waits out a
-- failed try, when the deliveries it already owes are next due: a new event joins its
-- destination's wait rather than asking a destination that is not answering again at once.
INSERT INTO application_webhook_deliveries (event_id, application_id, event_type, state, next_at, created_at)
VALUES (@event_id, @application_id, @event_type, 'pending',
        (SELECT COALESCE(MAX(d.next_at), CAST(@next_at AS TEXT))
           FROM application_webhook_deliveries d
          WHERE d.application_id = @application_id AND d.state = 'pending'
            AND d.next_at > CAST(@next_at AS TEXT)),
        @created_at);

-- name: PostponeApplicationWebhookDeliveries :execrows
-- Moves what an application's webhook is owed and due before @next_at to @next_at,
-- counting no try: a webhook billet could not tell opens waits a little, behind those
-- that can be sent, rather than holding the head of every look. Only while the webhook
-- that was read stands, by its version and data key: one set or tested since is not held
-- back by the old one's fault.
UPDATE application_webhook_deliveries
   SET next_at = @next_at
 WHERE application_webhook_deliveries.application_id = @application_id AND state = 'pending'
   AND next_at < CAST(@next_at AS TEXT)
   AND EXISTS (SELECT 1 FROM application_webhooks w
                WHERE w.application_id = application_webhook_deliveries.application_id
                  AND w.version = @version AND w.data_key_id = @data_key_id);

-- name: WakeApplicationWebhookDeliveries :execrows
-- Makes what an application's webhook is owed due at @now, its tries as they are: its
-- destination answered, so what waited out an earlier failure is sent at the next look.
UPDATE application_webhook_deliveries
   SET next_at = @now
 WHERE application_id = @application_id AND state = 'pending' AND next_at > CAST(@now AS TEXT);

-- name: WakeApplicationWebhookDelivery :execrows
-- Makes one delivery due at @now: an operator's test asks its destination now, and alone,
-- whatever the rest of what its webhook is owed waits for.
UPDATE application_webhook_deliveries
   SET next_at = @now
 WHERE event_id = @event_id AND state = 'pending';

-- name: RestartApplicationWebhookDeliveries :execrows
-- Starts what an application's webhook is owed afresh at @now, its tries and its wait: a
-- webhook set over another is a new destination, owed what the other was, with tries of
-- its own.
UPDATE application_webhook_deliveries
   SET next_at = @now, attempts = 0, last_error = ''
 WHERE application_id = @application_id AND state = 'pending';

-- name: ListApplicationsWithDueDeliveries :many
-- The applications owed a delivery now, the one owed longest first, bounded: an
-- application whose id sorts late is reached in its turn, never kept behind those that
-- are always owed something.
SELECT application_id
  FROM application_webhook_deliveries
 WHERE state = 'pending' AND next_at <= CAST(@now AS TEXT)
 GROUP BY application_id
 ORDER BY MIN(next_at), application_id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: WebhookDeliveryStillOwed :one
-- Whether a delivery is still owed to the webhook it was opened at, by its version and
-- data key: what the loop asks before each send, so a webhook removed or replaced in the
-- middle of a batch is sent nothing more of it.
SELECT CAST(COUNT(*) AS BIGINT)
  FROM application_webhook_deliveries d
  JOIN application_webhooks w ON w.application_id = d.application_id
 WHERE d.event_id = @event_id AND d.state = 'pending' AND w.version = @version
   AND w.data_key_id = @data_key_id;

-- name: MarkBrowserLiveViewOpened :execrows
-- Records a live view token's first open, once: no row is a token that opened before,
-- or none.
UPDATE browser_live_views
   SET opened_at = @opened_at
 WHERE view_id = @view_id AND opened_at = '';

-- name: ListDueApplicationWebhookDeliveries :many
-- What one application is owed now, in its stream's order, bounded. An event the log no
-- longer holds answers an empty payload, which is settled rather than owed for ever.
SELECT d.event_id, d.attempts, CAST(COALESCE(l.payload, '') AS TEXT) AS payload,
       CAST(COALESCE(l.seq, 0) AS BIGINT) AS seq
  FROM application_webhook_deliveries d
  LEFT JOIN application_event_log l ON l.id = d.event_id
 WHERE d.application_id = @application_id AND d.state = 'pending' AND d.next_at <= CAST(@now AS TEXT)
 ORDER BY CAST(COALESCE(l.seq, 0) AS BIGINT), d.event_id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: RetryApplicationWebhookDeliveries :execrows
-- A try of an application's webhook that may succeed if made again, counted against
-- every delivery it is owed at @now and moving each to @next_at: its destination failed,
-- not one event, so it is asked again once rather than once an event, and its backlog
-- ages together. Only while the webhook the try was sent to stands, by its version and
-- data key: an answer of a webhook replaced since changes nothing the new one is owed.
UPDATE application_webhook_deliveries
   SET attempts = attempts + 1, next_at = @next_at, last_error = @last_error
 WHERE application_webhook_deliveries.application_id = @application_id AND state = 'pending'
   AND next_at <= CAST(@now AS TEXT)
   AND EXISTS (SELECT 1 FROM application_webhooks w
                WHERE w.application_id = application_webhook_deliveries.application_id
                  AND w.version = @version AND w.data_key_id = @data_key_id);

-- name: GiveUpSpentApplicationWebhookDeliveries :execrows
-- Gives up on an application's deliveries whose tries are spent, with the try's words.
UPDATE application_webhook_deliveries
   SET state = 'failed', settled_at = @settled_at
 WHERE application_id = @application_id AND state = 'pending'
   AND attempts >= CAST(@max_attempts AS BIGINT);

-- name: SettleApplicationWebhookDelivery :execrows
-- Ends a delivery by its try's answer, delivered or given up on, once, and only while the
-- webhook it was sent to stands, by its version and data key: an answer of a webhook
-- replaced since leaves it owed to the one that stands.
UPDATE application_webhook_deliveries
   SET state = @state, attempts = attempts + 1, last_error = @last_error, settled_at = @settled_at
 WHERE event_id = @event_id AND state = 'pending'
   AND EXISTS (SELECT 1 FROM application_webhooks w
                WHERE w.application_id = application_webhook_deliveries.application_id
                  AND w.version = @version AND w.data_key_id = @data_key_id);

-- name: GiveUpApplicationWebhookDelivery :execrows
-- Gives up on a delivery with nothing to try (its webhook or its event gone), once,
-- counting no try.
UPDATE application_webhook_deliveries
   SET state = 'failed', last_error = @last_error, settled_at = @settled_at
 WHERE event_id = @event_id AND state = 'pending';

-- name: FailApplicationWebhookDeliveriesOf :execrows
-- Gives up on everything still owed to one application's webhook, with why.
UPDATE application_webhook_deliveries
   SET state = 'failed', last_error = @last_error, settled_at = @settled_at
 WHERE application_id = @application_id AND state = 'pending';

-- name: ReadApplicationWebhookDelivery :one
SELECT event_id, application_id, event_type, state, attempts, next_at, last_error, created_at, settled_at
  FROM application_webhook_deliveries
 WHERE event_id = @event_id;

-- name: CountApplicationWebhookDeliveriesOf :many
-- How many of one application's deliveries are in each state.
SELECT state, CAST(COUNT(*) AS BIGINT) AS deliveries
  FROM application_webhook_deliveries
 WHERE application_id = @application_id
 GROUP BY state
 ORDER BY state;

-- name: CountApplicationWebhookDeliveries :many
-- How many deliveries are in each state, every application's: the metric's gauge.
SELECT state, CAST(COUNT(*) AS BIGINT) AS deliveries
  FROM application_webhook_deliveries
 GROUP BY state
 ORDER BY state;

-- name: ListFailedApplicationWebhookDeliveries :many
-- One application's deliveries given up on, the most recent first, bounded, with each
-- event's type: why its webhook is not hearing.
SELECT d.event_id, d.event_type, d.attempts, d.last_error, d.settled_at
  FROM application_webhook_deliveries d
 WHERE d.application_id = @application_id AND d.state = 'failed'
 ORDER BY d.settled_at DESC, d.event_id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: DeleteSettledApplicationWebhookDeliveriesBefore :execrows
-- Forgets deliveries settled before @before. One still owed is kept.
DELETE FROM application_webhook_deliveries
 WHERE state <> 'pending' AND settled_at < CAST(@before AS TEXT);
