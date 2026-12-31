-- L03 T8 (ADR 0046): the facility profile a workspace's build trees are made in. It names one of
-- the workspace's industry facility profiles (industry_facility_profiles, keyed by workspace and
-- name). No foreign key: the profile belongs to industry, which planning does not import, and a
-- profile that is later renamed or removed leaves a name that matches nothing, which the planner
-- reads as "no facility profile" instead of choosing another. NULL means none was chosen.

ALTER TABLE planning_tree_settings
    ADD COLUMN facility_profile TEXT
        CHECK (facility_profile IS NULL OR length(facility_profile) BETWEEN 1 AND 80);
