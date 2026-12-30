-- Characters of pilot-a for the grants sync scenarios (G06.7A). The grants themselves are not seeded:
-- the scenarios consent for each character through the real endpoints, so each backend seals its own
-- refresh token with its own key format and writes its own schedules. The owner hash is what the
-- stand-in SSO signs for the character (the harness reads it from here).
INSERT INTO accounts_characters (character_id, workspace_id, character_name, is_primary, linked_at, owner_hash) VALUES
 (2112000011, '00000000000000000000000000000001', 'sync-ok',        0, 1764000000000, 'owner-sync-11'),
 (2112000012, '00000000000000000000000000000001', 'sync-limited',   0, 1764000000000, 'owner-sync-12'),
 (2112000013, '00000000000000000000000000000001', 'sync-outage',    0, 1764000000000, 'owner-sync-13'),
 (2112000014, '00000000000000000000000000000001', 'sync-refused',   0, 1764000000000, 'owner-sync-14'),
 (2112000015, '00000000000000000000000000000001', 'sync-rejected',  0, 1764000000000, 'owner-sync-15'),
 (2112000016, '00000000000000000000000000000001', 'sync-contracts', 0, 1764000000000, 'owner-sync-16'),
 (2112000017, '00000000000000000000000000000001', 'sync-wallet',    0, 1764000000000, 'owner-sync-17'),
 (2112000018, '00000000000000000000000000000001', 'sync-colonies',  0, 1764000000000, 'owner-sync-18'),
 (2112000019, '00000000000000000000000000000001', 'sync-industry',  0, 1764000000000, 'owner-sync-19'),
 (2112000020, '00000000000000000000000000000001', 'sync-skills',    0, 1764000000000, 'owner-sync-20');
