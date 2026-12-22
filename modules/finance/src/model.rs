//! Stored records and commit inputs. Amounts are ISK hundredths.

use kernel::{EveCharacterId, UnixMillis, WorkspaceId};

macro_rules! token_enum {
    ($(#[$m:meta])* $name:ident { $($variant:ident => $text:literal),+ $(,)? }) => {
        $(#[$m])*
        #[derive(Debug, Clone, Copy, PartialEq, Eq)]
        pub enum $name { $($variant),+ }

        impl $name {
            #[must_use]
            pub const fn as_str(self) -> &'static str {
                match self { $(Self::$variant => $text),+ }
            }

            #[must_use]
            pub fn parse(text: &str) -> Option<Self> {
                match text { $($text => Some(Self::$variant),)+ _ => None }
            }
        }
    };
}

token_enum!(
    /// Where a record came from. A wallet row carries the source record id.
    Origin { Manual => "manual", Wallet => "wallet" }
);

token_enum!(
    /// What the pilot says an activity was. `Unclassified` is the honest default.
    Category {
        Unclassified => "unclassified",
        Gas => "gas",
        Pi => "pi",
        Manufacturing => "manufacturing",
        Ratting => "ratting",
        Hauling => "hauling",
        Trading => "trading",
        Other => "other",
    }
);

token_enum!(
    /// The journal rows kept: the ISK of a market transaction and its two fees.
    JournalKind {
        MarketTransaction => "market_transaction",
        TransactionTax => "transaction_tax",
        BrokersFee => "brokers_fee",
    }
);

token_enum!(TransferKind { Isk => "isk", Goods => "goods" });

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct NewLot {
    pub workspace: WorkspaceId,
    pub character: Option<EveCharacterId>,
    pub type_id: u32,
    pub quantity: u64,
    /// `None`: the pilot does not know what was paid.
    pub unit_cost: Option<i64>,
    pub fees: i64,
    pub location_id: Option<u64>,
    pub acquired_at: UnixMillis,
    pub category: Category,
    pub note: String,
    pub author: String,
    pub now: UnixMillis,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct NewSale {
    pub workspace: WorkspaceId,
    pub character: Option<EveCharacterId>,
    pub type_id: u32,
    pub quantity: u64,
    pub unit_price: i64,
    /// `None`: fees not entered yet; the sale stays unreconciled.
    pub fees: Option<i64>,
    pub location_id: Option<u64>,
    pub sold_at: UnixMillis,
    pub category: Category,
    pub note: String,
    pub author: String,
    pub now: UnixMillis,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct NewTransfer {
    pub workspace: WorkspaceId,
    pub kind: TransferKind,
    pub from_character: EveCharacterId,
    pub to_character: EveCharacterId,
    pub type_id: Option<u32>,
    pub quantity: Option<u64>,
    pub amount: Option<i64>,
    pub moved_at: UnixMillis,
    pub note: String,
    pub author: String,
    pub now: UnixMillis,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Lot {
    pub id: String,
    pub origin: Origin,
    pub adopted: bool,
    pub character: Option<EveCharacterId>,
    pub source_ref: Option<u64>,
    pub type_id: u32,
    pub quantity: u64,
    pub unit_cost: Option<i64>,
    /// Fees stored on the record itself (manual entry).
    pub fees: i64,
    pub location_id: Option<u64>,
    pub acquired_at: UnixMillis,
    pub category: Category,
    pub note: String,
    pub version: u64,
    pub author: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Sale {
    pub id: String,
    pub origin: Origin,
    pub adopted: bool,
    pub character: Option<EveCharacterId>,
    pub source_ref: Option<u64>,
    pub journal_ref: Option<u64>,
    pub type_id: u32,
    pub quantity: u64,
    pub unit_price: i64,
    pub fees_manual: Option<i64>,
    pub fees_author: Option<String>,
    pub fees_at: Option<UnixMillis>,
    pub location_id: Option<u64>,
    pub sold_at: UnixMillis,
    pub category: Category,
    pub note: String,
    pub version: u64,
    pub author: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Transfer {
    pub id: String,
    pub kind: TransferKind,
    pub from_character: EveCharacterId,
    pub to_character: EveCharacterId,
    pub type_id: Option<u32>,
    pub quantity: Option<u64>,
    pub amount: Option<i64>,
    pub moved_at: UnixMillis,
    pub note: String,
    pub author: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct JournalRow {
    pub character: EveCharacterId,
    pub journal_id: u64,
    pub kind: JournalKind,
    pub amount: i64,
    pub context_id: Option<u64>,
    pub context_id_type: Option<String>,
    pub entry_at: UnixMillis,
}

/// One market transaction of the wallet.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct WalletTransaction {
    pub transaction_id: u64,
    pub journal_ref_id: u64,
    pub type_id: u32,
    pub quantity: u64,
    pub unit_price: i64,
    pub is_buy: bool,
    pub location_id: u64,
    pub date: UnixMillis,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct WalletJournal {
    pub journal_id: u64,
    pub kind: JournalKind,
    pub amount: i64,
    pub context_id: Option<u64>,
    pub context_id_type: Option<String>,
    pub date: UnixMillis,
}

/// A complete wallet read of one character, ready to publish.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct WalletCommit {
    pub workspace: WorkspaceId,
    pub character: EveCharacterId,
    pub now: UnixMillis,
    pub observed_at: Option<UnixMillis>,
    pub skipped_invalid: u32,
    pub skipped_other: u32,
    pub transactions: Vec<WalletTransaction>,
    pub journal: Vec<WalletJournal>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct CommitReport {
    pub lots_new: u32,
    pub sales_new: u32,
    pub journal_new: u32,
    /// Rows already stored: counted once, not stored again.
    pub duplicates: u32,
    /// Manual records a wallet row matched and took over.
    pub adopted: u32,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SourceInfo {
    pub character: EveCharacterId,
    pub committed_at: UnixMillis,
    pub observed_at: Option<UnixMillis>,
    pub skipped_invalid: u32,
    pub skipped_other: u32,
}

/// Everything a workspace has, read in one transaction.
#[derive(Debug, Clone, PartialEq, Eq, Default)]
pub struct Snapshot {
    pub lots: Vec<Lot>,
    pub sales: Vec<Sale>,
    pub journal: Vec<JournalRow>,
    pub transfers: Vec<Transfer>,
    pub sources: Vec<SourceInfo>,
}
