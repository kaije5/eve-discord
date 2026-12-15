use kernel::Queue;

use crate::JobsError;

/// Builds namespaced Redis key names so environments never collide.
#[derive(Debug, Clone)]
pub struct Keys {
    ns: String,
}

impl Keys {
    pub fn new(namespace: &str) -> Result<Keys, JobsError> {
        if namespace.trim().is_empty() {
            return Err(JobsError::Config("key namespace must not be empty".into()));
        }
        Ok(Keys {
            ns: namespace.to_owned(),
        })
    }

    fn key(&self, name: &str) -> String {
        format!("{}:{name}", self.ns)
    }

    /// Prefix shared by every stream name: `{namespace}:`.
    #[must_use]
    pub fn stream_prefix(&self) -> String {
        format!("{}:", self.ns)
    }

    #[must_use]
    pub fn stream(&self, queue: Queue) -> String {
        self.key(queue.stream_suffix())
    }

    #[must_use]
    pub fn dead_letter(&self) -> String {
        self.key("jobs:dead-letter")
    }

    #[must_use]
    pub fn delayed(&self) -> String {
        self.key("jobs:delayed")
    }

    #[must_use]
    pub fn lease(&self, name: &str) -> String {
        self.key(&format!("lock:{name}"))
    }

    /// A short-lived value read once, such as OAuth login state: `{namespace}:tmp:{key}`.
    #[must_use]
    pub fn ephemeral(&self, key: &str) -> String {
        self.key(&format!("tmp:{key}"))
    }

    /// Set when Redis is first used; its absence at startup means Redis lost its data.
    #[must_use]
    pub fn epoch(&self) -> String {
        self.key("epoch")
    }
}
