-- +goose Up
ALTER TABLE monitors ADD CONSTRAINT monitors_frequency_minimum
 CHECK (frequency = 0 OR frequency >= 60) NOT VALID;

-- Preserve longer delays and suspension. An obsolete claim cannot start
-- another check, and converted schedules wait at least one hour.
UPDATE monitors SET frequency=60,revision=revision+1,
 schedule_claim=NULL,claim_until=NULL,
 next_due=CASE WHEN NOT paused THEN
   greatest(next_due,statement_timestamp()+interval '1 hour'+floor(random()*31)*interval '1 second')
 END
 WHERE frequency BETWEEN 1 AND 59;

ALTER TABLE monitors VALIDATE CONSTRAINT monitors_frequency_minimum;

-- +goose Down
ALTER TABLE monitors DROP CONSTRAINT monitors_frequency_minimum;
