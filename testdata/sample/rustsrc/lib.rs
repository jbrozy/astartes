//! Tiny key-value store used to exercise the indexer.
use std::collections::HashMap;
use std::sync::{Arc, Mutex};

/// Errors returned by the store.
#[derive(Debug, Clone, PartialEq)]
pub enum StoreError {
    NotFound(String),
    Full,
}

/// Something that can persist bytes.
pub trait Backend: Send + Sync {
    fn put(&mut self, key: &str, value: Vec<u8>) -> Result<(), StoreError>;
    fn get(&self, key: &str) -> Result<Vec<u8>, StoreError>;
}

#[derive(Default)]
pub struct MemBackend {
    map: HashMap<String, Vec<u8>>,
    limit: usize,
}

impl Backend for MemBackend {
    fn put(&mut self, key: &str, value: Vec<u8>) -> Result<(), StoreError> {
        if self.limit > 0 && self.map.len() >= self.limit {
            return Err(StoreError::Full);
        }
        self.map.insert(key.to_string(), value);
        Ok(())
    }
    fn get(&self, key: &str) -> Result<Vec<u8>, StoreError> {
        self.map.get(key).cloned().ok_or_else(|| StoreError::NotFound(key.into()))
    }
}

pub struct StoreBuilder { limit: usize }

impl StoreBuilder {
    pub fn new() -> Self { StoreBuilder { limit: 0 } }
    pub fn limit(mut self, n: usize) -> Self { self.limit = n; self }
    pub fn build(self) -> Store {
        Store { inner: Arc::new(Mutex::new(MemBackend { map: HashMap::new(), limit: self.limit })) }
    }
}

/// Thread-safe store facade.
pub struct Store { inner: Arc<Mutex<MemBackend>> }

impl Store {
    pub fn set(&self, k: &str, v: &[u8]) -> Result<(), StoreError> {
        let mut g = self.inner.lock().unwrap();
        g.put(k, v.to_vec())?;
        Ok(())
    }
}

impl Drop for Store {
    fn drop(&mut self) {}
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn put_get() {
        let s = StoreBuilder::new().limit(2).build();
        assert!(s.set("a", b"1").is_ok());
    }
}
