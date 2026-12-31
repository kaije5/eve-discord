-- L03 (ADR 0046): the reference from a build line to the goal that makes its part is checked when
-- the transaction ends, not at the end of each statement. Erasing a workspace removes all its goals in
-- one statement; a goal that is the child of another can be removed before the lines of its parent
-- have gone with the parent, and the check at the end of the statement then refused the delete for
-- some goal ids. At commit every line of a removed goal is gone, so only a line that names a goal
-- that no longer exists is refused, which is what the key is for.

ALTER TABLE planning_lines DROP CONSTRAINT planning_lines_build_goal_fkey;
ALTER TABLE planning_lines
    ADD CONSTRAINT planning_lines_build_goal_fkey FOREIGN KEY (build_goal) REFERENCES planning_goals (goal_id)
    DEFERRABLE INITIALLY DEFERRED;
