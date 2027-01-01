-- ESI paginates a market's orders and each page has its own ETag. A 304 on page 1 says nothing about
-- page 2, so a confirmation must rest on every page: page_etags holds the ETag of each page of the
-- stored read, in page order (its length is the page count). NULL: stored before the validators were
-- kept, so the market is read in full once and never confirmed from what is stored. The column is
-- nullable, so existing rows need no rewrite.
ALTER TABLE market_data_snapshots ADD COLUMN page_etags TEXT[];
