-- The catalog of the snapshot came from release R1 and its fingerprint is the one the controlled
-- export (backend/internal/parity/harness_sde_test.go, default variant) announces: the table
-- versions in bytewise order, as the reference writes them. A refresh finds nothing to do.
INSERT INTO market_data_sde_release (id, release_id, fingerprint, imported_at) VALUES
 (1, 'R1', 'groups=v1-groups;mapRegions=v1-mapRegions;mapSolarSystems=v1-mapSolarSystems;npcCorporations=v1-npcCorporations;npcStations=v1-npcStations;stationOperations=v1-stationOperations;types=v1-types', 1764000000000);
