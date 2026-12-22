//! Character wallet (`esi-wallet.read_character_wallet.v1`): the journal (paged) and the market
//! transactions. A list is complete or it is an error. The bearer token never appears in an error.

use kernel::{EveCharacterId, Isk, UnixMillis};
use secrecy::SecretString;
use serde::Deserialize;
use serde_json::value::RawValue;

use super::contracts::parse_iso;
use super::{parse_http_date, EsiClient, EsiError, EsiResponse};

/// One wallet journal row. `amount` is signed ISK hundredths: negative means ISK left the wallet.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiJournalEntry {
    pub id: u64,
    pub ref_type: String,
    pub amount: i64,
    pub context_id: Option<u64>,
    pub context_id_type: Option<String>,
    pub date: UnixMillis,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct JournalFetch {
    pub entries: Vec<EsiJournalEntry>,
    pub observed_at: Option<UnixMillis>,
    pub expires: Option<UnixMillis>,
    /// Rows dropped for missing or malformed fields.
    pub skipped_invalid: u32,
}

/// One market transaction. `unit_price` is ISK hundredths per unit.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiWalletTransaction {
    pub transaction_id: u64,
    /// The journal row that carries this transaction's ISK.
    pub journal_ref_id: u64,
    pub type_id: u32,
    pub quantity: u64,
    pub unit_price: i64,
    pub is_buy: bool,
    pub location_id: u64,
    pub date: UnixMillis,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TransactionsFetch {
    pub transactions: Vec<EsiWalletTransaction>,
    pub observed_at: Option<UnixMillis>,
    pub expires: Option<UnixMillis>,
    pub skipped_invalid: u32,
}

const MAX_PAGES: u32 = 500;
const JOURNAL_GROUP: &str = "character-wallet-journal";
const TRANSACTIONS_GROUP: &str = "character-wallet-transactions";

#[derive(Deserialize)]
struct RawEntry {
    id: u64,
    ref_type: String,
    amount: Box<RawValue>,
    context_id: Option<u64>,
    context_id_type: Option<String>,
    date: String,
}

#[derive(Deserialize)]
struct RawTransaction {
    transaction_id: u64,
    journal_ref_id: u64,
    type_id: u32,
    quantity: u64,
    unit_price: Box<RawValue>,
    is_buy: bool,
    location_id: u64,
    date: String,
}

/// A signed decimal with at most two decimals, as exact hundredths. Exponents are refused.
fn signed_isk(raw: &RawValue) -> Option<i64> {
    let text = raw.get().trim();
    match text.strip_prefix('-') {
        Some(rest) => Isk::parse(rest).ok().map(|v| -v.hundredths()),
        None => Isk::parse(text).ok().map(Isk::hundredths),
    }
}

fn parse_entry(raw: &RawValue) -> Option<EsiJournalEntry> {
    let r: RawEntry = serde_json::from_str(raw.get()).ok()?;
    Some(EsiJournalEntry {
        id: r.id,
        ref_type: r.ref_type,
        amount: signed_isk(&r.amount)?,
        context_id: r.context_id,
        context_id_type: r.context_id_type,
        date: parse_iso(&r.date)?,
    })
}

fn parse_transaction(raw: &RawValue) -> Option<EsiWalletTransaction> {
    let r: RawTransaction = serde_json::from_str(raw.get()).ok()?;
    let unit_price = signed_isk(&r.unit_price).filter(|p| *p >= 0)?;
    if r.quantity == 0 {
        return None;
    }
    Some(EsiWalletTransaction {
        transaction_id: r.transaction_id,
        journal_ref_id: r.journal_ref_id,
        type_id: r.type_id,
        quantity: r.quantity,
        unit_price,
        is_buy: r.is_buy,
        location_id: r.location_id,
        date: parse_iso(&r.date)?,
    })
}

fn elements(response: &EsiResponse) -> Result<Vec<Box<RawValue>>, EsiError> {
    serde_json::from_slice(&response.body)
        .map_err(|_| EsiError::Protocol("response is not a JSON array".into()))
}

impl EsiClient {
    /// The journal of `character`: every page, one `Last-Modified`, one `X-Pages`.
    pub async fn wallet_journal(
        &self,
        character: EveCharacterId,
        token: &SecretString,
    ) -> Result<JournalFetch, EsiError> {
        let path =
            |page: u32| format!("/characters/{}/wallet/journal?page={page}", character.get());
        let first = self.get_authed(&path(1), JOURNAL_GROUP, token).await?;
        let last_modified = first.last_modified.clone();
        let pages = first.pages.unwrap_or(1);
        if pages == 0 || pages > MAX_PAGES {
            return Err(EsiError::Protocol("unexpected number of pages".into()));
        }
        let mut entries = Vec::new();
        let mut skipped_invalid = 0;
        let mut collect = |response: &EsiResponse| -> Result<(), EsiError> {
            for element in elements(response)? {
                match parse_entry(&element) {
                    Some(entry) => entries.push(entry),
                    None => skipped_invalid += 1,
                }
            }
            Ok(())
        };
        collect(&first)?;
        for page in 2..=pages {
            let next = self.get_authed(&path(page), JOURNAL_GROUP, token).await?;
            if next.last_modified != last_modified {
                return Err(EsiError::Inconsistent(
                    "Last-Modified changed between pages".into(),
                ));
            }
            if next.pages.unwrap_or(1) != pages {
                return Err(EsiError::Inconsistent(
                    "X-Pages changed between pages".into(),
                ));
            }
            collect(&next)?;
        }
        Ok(JournalFetch {
            entries,
            observed_at: last_modified.as_deref().and_then(parse_http_date),
            expires: first.expires,
            skipped_invalid,
        })
    }

    /// The recent market transactions of `character` (one response; ESI does not page it).
    pub async fn wallet_transactions(
        &self,
        character: EveCharacterId,
        token: &SecretString,
    ) -> Result<TransactionsFetch, EsiError> {
        let path = format!("/characters/{}/wallet/transactions", character.get());
        let response = self.get_authed(&path, TRANSACTIONS_GROUP, token).await?;
        let mut transactions = Vec::new();
        let mut skipped_invalid = 0;
        for element in elements(&response)? {
            match parse_transaction(&element) {
                Some(t) => transactions.push(t),
                None => skipped_invalid += 1,
            }
        }
        Ok(TransactionsFetch {
            transactions,
            observed_at: response.last_modified.as_deref().and_then(parse_http_date),
            expires: response.expires,
            skipped_invalid,
        })
    }
}

#[cfg(test)]
mod tests {
    use std::sync::Arc;
    use std::time::Duration;

    use kernel::{EveCharacterId, ManualClock, UnixMillis};
    use secrecy::SecretString;
    use url::Url;
    use wiremock::matchers::{header, method, path, query_param};
    use wiremock::{Mock, MockServer, ResponseTemplate};

    use crate::{EsiClient, EsiConfig, EsiError};

    const LM: &str = "Tue, 15 Dec 2026 14:34:22 GMT";
    const CHARACTER: u64 = 2_112_625_428;

    fn client(server: &MockServer) -> EsiClient {
        EsiClient::new(
            EsiConfig {
                base_url: Url::parse(&server.uri()).unwrap(),
                user_agent: "test".into(),
                compatibility_date: "2026-12-01".into(),
                timeout: Duration::from_secs(5),
                token_reserve: 0,
                max_body_bytes: 1 << 20,
            },
            Arc::new(ManualClock::new(UnixMillis(1_000_000))),
        )
        .unwrap()
    }

    fn token() -> SecretString {
        SecretString::from("tok-secret-123".to_owned())
    }

    fn entry(id: u64, ref_type: &str, amount: &str) -> String {
        format!(
            r#"{{"id":{id},"ref_type":"{ref_type}","amount":{amount},"balance":1.0,"context_id":777,"context_id_type":"market_transaction_id","date":"2026-12-15T05:58:09Z","first_party_id":1,"second_party_id":2,"description":"d"}}"#
        )
    }

    fn journal_page(n: u32, pages: u32, lm: &str, rows: &[String]) -> Mock {
        Mock::given(method("GET"))
            .and(path(format!("/characters/{CHARACTER}/wallet/journal")))
            .and(query_param("page", n.to_string()))
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("x-pages", pages.to_string().as_str())
                    .insert_header("last-modified", lm)
                    .set_body_string(format!("[{}]", rows.join(","))),
            )
    }

    #[tokio::test]
    async fn journal_reads_every_page_with_bearer_and_exact_signed_isk() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(header("authorization", "Bearer tok-secret-123"))
            .and(path(format!("/characters/{CHARACTER}/wallet/journal")))
            .and(query_param("page", "1"))
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("x-pages", "2")
                    .insert_header("last-modified", LM)
                    .set_body_string(format!("[{}]", entry(1, "transaction_tax", "-1500.55"))),
            )
            .mount(&server)
            .await;
        journal_page(2, 2, LM, &[entry(2, "market_transaction", "250000")])
            .mount(&server)
            .await;
        let got = client(&server)
            .wallet_journal(EveCharacterId::new(CHARACTER), &token())
            .await
            .unwrap();
        assert_eq!(got.entries.len(), 2);
        assert_eq!(got.entries[0].amount, -150_055);
        assert_eq!(got.entries[0].ref_type, "transaction_tax");
        assert_eq!(got.entries[0].context_id, Some(777));
        assert_eq!(
            got.entries[0].context_id_type.as_deref(),
            Some("market_transaction_id")
        );
        assert_eq!(got.entries[1].amount, 25_000_000);
        assert!(got.observed_at.is_some());
    }

    #[tokio::test]
    async fn journal_that_changes_between_pages_is_an_error() {
        let server = MockServer::start().await;
        journal_page(1, 2, LM, &[entry(1, "transaction_tax", "-1")])
            .mount(&server)
            .await;
        journal_page(
            2,
            2,
            "Tue, 15 Dec 2026 14:39:22 GMT",
            &[entry(2, "brokers_fee", "-1")],
        )
        .mount(&server)
        .await;
        let got = client(&server)
            .wallet_journal(EveCharacterId::new(CHARACTER), &token())
            .await;
        assert!(matches!(got, Err(EsiError::Inconsistent(_))));
    }

    #[tokio::test]
    async fn journal_rows_that_cannot_be_read_are_counted_not_guessed() {
        let server = MockServer::start().await;
        journal_page(
            1,
            1,
            LM,
            &[
                entry(1, "brokers_fee", "-5"),
                r#"{"id":2,"ref_type":"brokers_fee"}"#.to_owned(),
                entry(3, "brokers_fee", "1e3"),
            ],
        )
        .mount(&server)
        .await;
        let got = client(&server)
            .wallet_journal(EveCharacterId::new(CHARACTER), &token())
            .await
            .unwrap();
        assert_eq!((got.entries.len(), got.skipped_invalid), (1, 2));
    }

    #[tokio::test]
    async fn transactions_are_read_with_exact_price() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path(format!("/characters/{CHARACTER}/wallet/transactions")))
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("last-modified", LM)
                    .set_body_string(
                        r#"[{"transaction_id":777,"journal_ref_id":5,"type_id":34,"quantity":40,"unit_price":5.25,"is_buy":false,"location_id":60003760,"client_id":9,"date":"2026-12-15T05:58:09Z"},{"transaction_id":"x"}]"#,
                    ),
            )
            .mount(&server)
            .await;
        let got = client(&server)
            .wallet_transactions(EveCharacterId::new(CHARACTER), &token())
            .await
            .unwrap();
        assert_eq!((got.transactions.len(), got.skipped_invalid), (1, 1));
        let t = &got.transactions[0];
        assert_eq!(
            (t.transaction_id, t.journal_ref_id, t.quantity),
            (777, 5, 40)
        );
        assert_eq!(t.unit_price, 525);
        assert!(!t.is_buy);
        assert_eq!(t.location_id, 60_003_760);
    }

    #[tokio::test]
    async fn refused_token_error_never_shows_the_token() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .respond_with(ResponseTemplate::new(403))
            .mount(&server)
            .await;
        let err = client(&server)
            .wallet_transactions(EveCharacterId::new(CHARACTER), &token())
            .await
            .unwrap_err();
        assert!(matches!(err, EsiError::Unauthorized(403)));
        assert!(!format!("{err:?}{err}").contains("tok-secret-123"));
    }
}
