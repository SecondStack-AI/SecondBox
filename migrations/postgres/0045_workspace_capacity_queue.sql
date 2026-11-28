-- Queue position derives from accepted Operations, not a separate ticket table.
CREATE SEQUENCE secondbox.workspace_capacity_sequence;
ALTER TABLE secondbox.operations
    ADD COLUMN admission_pool text,
    ADD COLUMN admission_resource_account jsonb,
    ADD COLUMN admission_principal jsonb,
    ADD COLUMN admission_wait_reason text NOT NULL DEFAULT 'earlier_requests',
    ADD COLUMN admission_sequence bigint,
    ADD COLUMN admitted_at timestamptz;

CREATE UNIQUE INDEX operations_admission_sequence_idx
    ON secondbox.operations (admission_sequence)
    WHERE admission_sequence IS NOT NULL;

CREATE INDEX operations_admission_queue_idx
    ON secondbox.operations (admission_pool, admission_sequence)
    INCLUDE (capacity_wait_deadline)
    WHERE admission_sequence IS NOT NULL AND admitted_at IS NULL
      AND state IN ('pending', 'running');

CREATE UNIQUE INDEX operations_live_admission_sandbox_idx
    ON secondbox.operations (sandbox_id)
    WHERE admission_sequence IS NOT NULL AND state IN ('pending', 'running');
