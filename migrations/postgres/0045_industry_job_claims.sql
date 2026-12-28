-- L01 review fix: an observed ESI job installs at most one plan. Without this, a job that stays
-- in ESI's cached list after its plan was delivered would match the next plan for the same
-- blueprint and run count, and install it with the old end time.
CREATE TABLE industry_job_claims (
    workspace_id TEXT   NOT NULL
        CHECK (length(workspace_id) = 32 AND workspace_id !~ '[^0-9a-f]')
        REFERENCES accounts_workspaces (workspace_id) ON DELETE CASCADE,
    character_id BIGINT NOT NULL CHECK (character_id >= 0),
    job_id       BIGINT NOT NULL CHECK (job_id >= 0),
    plan_id      TEXT   NOT NULL UNIQUE REFERENCES industry_plans (plan_id) ON DELETE CASCADE,
    PRIMARY KEY (workspace_id, character_id, job_id)
);
