use std::future::Future;

use tokio::task::{JoinError, JoinSet};
use tokio_util::sync::CancellationToken;

#[derive(Default)]
pub struct SessionRuntime {
    session_generation: u64,
    cancellation: Option<CancellationToken>,
    tasks: JoinSet<()>,
    task_failure: Option<JoinError>,
}

impl SessionRuntime {
    pub async fn start(&mut self) -> Result<u64, JoinError> {
        self.shutdown().await?;
        self.session_generation = self
            .session_generation
            .checked_add(1)
            .expect("session generation exhausted");
        self.cancellation = Some(CancellationToken::new());
        Ok(self.session_generation)
    }

    pub fn accepts(&self, generation: u64) -> bool {
        self.cancellation.is_some() && generation == self.session_generation
    }

    pub fn spawn(
        &mut self,
        generation: u64,
        task: impl Future<Output = ()> + Send + 'static,
    ) -> bool {
        if !self.accepts(generation) {
            return false;
        }
        let cancellation = self.cancellation.as_ref().unwrap().clone();
        while let Some(result) = self.tasks.try_join_next() {
            if let Err(err) = result {
                self.cancellation.take().unwrap().cancel();
                self.task_failure = Some(err);
                return false;
            }
        }
        self.tasks.spawn(async move {
            tokio::select! {
                biased;
                _ = cancellation.cancelled() => {}
                _ = task => {}
            }
        });
        true
    }

    pub async fn shutdown(&mut self) -> Result<(), JoinError> {
        if let Some(cancellation) = self.cancellation.take() {
            cancellation.cancel();
        }
        let mut result = self.task_failure.take().map_or(Ok(()), Err);
        while let Some(joined) = self.tasks.join_next().await {
            result = result.and(joined);
        }
        result
    }
}

impl Drop for SessionRuntime {
    fn drop(&mut self) {
        if let Some(cancellation) = self.cancellation.take() {
            cancellation.cancel();
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::sync::oneshot;

    #[tokio::test]
    async fn generation_switch_drains_tasks_and_discards_stale_callbacks() {
        let mut runtime = SessionRuntime::default();
        let old = runtime.start().await.unwrap();
        let (started, running) = oneshot::channel();
        let (release, waiting) = oneshot::channel::<()>();
        assert!(runtime.spawn(old, async move {
            started.send(()).unwrap();
            let _ = waiting.await;
        }));
        running.await.unwrap();
        let current = runtime.start().await.unwrap();
        assert!(release.is_closed());
        assert!(current > old);
        assert!(!runtime.accepts(old));
        assert!(!runtime.spawn(old, async { panic!("stale callback ran") }));
        assert!(runtime.accepts(current));
        runtime.shutdown().await.unwrap();
        assert!(!runtime.accepts(current));
    }
}
