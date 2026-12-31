-- L03 (ADR 0046): a line may have the policy build. A build line names the goal that makes the part;
-- no other line names one. Existing lines are wait or buy with no child goal, so they stay valid.

ALTER TABLE planning_lines DROP CONSTRAINT planning_lines_policy_check;
ALTER TABLE planning_lines ADD CONSTRAINT planning_lines_policy_check
    CHECK (policy IN ('wait', 'buy', 'build'));

ALTER TABLE planning_lines
    ADD COLUMN build_goal TEXT REFERENCES planning_goals (goal_id)
        CHECK (build_goal IS NULL OR (length(build_goal) = 32 AND build_goal !~ '[^0-9a-f]'));
ALTER TABLE planning_lines ADD CONSTRAINT planning_lines_build_goal_matches_policy
    CHECK ((policy = 'build') = (build_goal IS NOT NULL));
CREATE INDEX planning_lines_build_goal ON planning_lines (build_goal) WHERE build_goal IS NOT NULL;
