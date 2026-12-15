use std::collections::HashMap;

use kernel::{BoxedJobRegistration, JobRegistrar, Queue};

use crate::JobsError;

/// Collects job registrations from modules. Duplicate job types are recorded and reported by
/// `finish`, never panicked on.
#[derive(Default)]
pub struct Registry {
    items: Vec<BoxedJobRegistration>,
    error: Option<String>,
}

impl Registry {
    #[must_use]
    pub fn new() -> Self {
        Self::default()
    }

    pub fn finish(self) -> Result<RegistryReady, JobsError> {
        if let Some(error) = self.error {
            return Err(JobsError::Config(error));
        }
        let mut queues: Vec<Queue> = Vec::new();
        let mut by_type = HashMap::new();
        for item in self.items {
            if !queues.contains(&item.queue) {
                queues.push(item.queue);
            }
            by_type.insert(item.job_type, item);
        }
        Ok(RegistryReady { by_type, queues })
    }
}

impl JobRegistrar for Registry {
    fn register_boxed(&mut self, registration: BoxedJobRegistration) {
        if self
            .items
            .iter()
            .any(|i| i.job_type == registration.job_type)
        {
            self.error.get_or_insert_with(|| {
                format!("job type {} is registered twice", registration.job_type)
            });
        } else {
            self.items.push(registration);
        }
    }
}

/// A validated set of registrations.
pub struct RegistryReady {
    pub(crate) by_type: HashMap<&'static str, BoxedJobRegistration>,
    pub(crate) queues: Vec<Queue>,
}

impl RegistryReady {
    pub(crate) fn get(&self, job_type: &str) -> Option<&BoxedJobRegistration> {
        self.by_type.get(job_type)
    }
}
