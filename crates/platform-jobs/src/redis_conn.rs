use std::time::Duration;

use redis::aio::{ConnectionManager, ConnectionManagerConfig};
use secrecy::ExposeSecret;

use crate::{JobsConfig, JobsError};

/// A cheaply cloneable, auto-reconnecting Redis connection.
#[derive(Clone)]
pub struct RedisPool(ConnectionManager);

impl RedisPool {
    /// Connects once. Errors name only the failure kind, never the URL.
    pub async fn connect(config: &JobsConfig) -> Result<RedisPool, JobsError> {
        let client = redis::Client::open(config.redis_url.expose_secret())
            .map_err(|_| JobsError::Config("invalid redis url".into()))?;
        let manager_config = ConnectionManagerConfig::new()
            .set_number_of_retries(1)
            .set_connection_timeout(Some(Duration::from_secs(3)))
            .set_response_timeout(Some(Duration::from_secs(10)));
        let manager = ConnectionManager::new_with_config(client, manager_config).await?;
        Ok(RedisPool(manager))
    }

    /// Readiness check: one `PING` round trip. The pool's response timeout bounds it.
    pub async fn ping(&self) -> Result<(), JobsError> {
        let mut conn = self.connection();
        let reply: String = redis::cmd("PING").query_async(&mut conn).await?;
        if reply == "PONG" {
            Ok(())
        } else {
            Err(JobsError::Config("unexpected PING reply".into()))
        }
    }

    /// A handle for issuing commands.
    #[must_use]
    pub fn connection(&self) -> ConnectionManager {
        self.0.clone()
    }
}
