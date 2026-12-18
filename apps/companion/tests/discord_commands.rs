#![allow(clippy::unwrap_used, clippy::expect_used)]

use companion::discord::command_set;

fn names(dashboard: bool) -> Vec<String> {
    command_set(dashboard, false)
        .iter()
        .map(|c| c.name.to_string())
        .collect()
}

#[test]
fn the_dashboard_command_exists_only_when_web_is_enabled() {
    assert!(!names(false).contains(&"eve-dashboard".to_owned()));
    assert!(names(true).contains(&"eve-dashboard".to_owned()));
}

#[test]
fn every_existing_command_stays_registered_either_way() {
    let off = names(false);
    for existing in [
        "eve-login",
        "eve-logout",
        "eve-profile",
        "eve-test-notification",
        "eve-delete-account",
        "eve-help",
    ] {
        assert!(off.contains(&existing.to_owned()), "{existing}");
    }
    let on = names(true);
    for name in &off {
        assert!(on.contains(name), "{name} disappeared with web on");
    }
    assert_eq!(on.len(), off.len() + 1);
}

#[test]
fn the_trips_command_exists_only_when_logistics_is_enabled() {
    let off: Vec<String> = command_set(true, false)
        .iter()
        .map(|c| c.name.to_string())
        .collect();
    let on: Vec<String> = command_set(true, true)
        .iter()
        .map(|c| c.name.to_string())
        .collect();
    assert!(!off.contains(&"eve-trips".to_owned()));
    assert!(on.contains(&"eve-trips".to_owned()));
    assert_eq!(on.len(), off.len() + 1);
}
