//! Bounded reading of upstream response bodies.

/// Largest body accepted from any EVE endpoint (metadata, token, key set).
pub(crate) const MAX_BODY: usize = 256 * 1024;

/// Why a body could not be read.
#[derive(Debug, PartialEq, Eq)]
pub(crate) enum BodyError {
    TooLarge,
    CutOff,
}

/// Reads the body chunk by chunk and stops as soon as it exceeds `limit`, so a hostile or broken
/// endpoint cannot make the process buffer an unbounded response. A declared `Content-Length`
/// above the limit is refused before any byte is read.
pub(crate) async fn read_limited(
    mut response: reqwest::Response,
    limit: usize,
) -> Result<Vec<u8>, BodyError> {
    if response
        .content_length()
        .is_some_and(|declared| declared > limit as u64)
    {
        return Err(BodyError::TooLarge);
    }
    let mut body = Vec::new();
    while let Some(chunk) = response.chunk().await.map_err(|_| BodyError::CutOff)? {
        if body.len() + chunk.len() > limit {
            return Err(BodyError::TooLarge);
        }
        body.extend_from_slice(&chunk);
    }
    Ok(body)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::Duration;
    use tokio::io::AsyncWriteExt;
    use tokio::net::TcpListener;

    /// Serves `head` and then each of `chunks`. With `finish` it ends the chunked body;
    /// without it the connection stays open, like a server that streams forever.
    async fn hanging_server(head: &'static str, chunks: Vec<Vec<u8>>, finish: bool) -> String {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        tokio::spawn(async move {
            let (mut socket, _) = listener.accept().await.unwrap();
            let mut buf = [0u8; 1024];
            let _ = tokio::io::AsyncReadExt::read(&mut socket, &mut buf).await;
            socket.write_all(head.as_bytes()).await.unwrap();
            for chunk in chunks {
                let _ = socket
                    .write_all(format!("{:x}\r\n", chunk.len()).as_bytes())
                    .await;
                let _ = socket.write_all(&chunk).await;
                let _ = socket.write_all(b"\r\n").await;
            }
            if finish {
                let _ = socket.write_all(b"0\r\n\r\n").await;
            }
            tokio::time::sleep(Duration::from_secs(30)).await;
        });
        format!("http://{addr}/")
    }

    fn client() -> reqwest::Client {
        reqwest::Client::builder()
            .timeout(Duration::from_secs(5))
            .build()
            .unwrap()
    }

    #[tokio::test]
    async fn a_body_within_the_limit_is_returned_whole() {
        let url = hanging_server(
            "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n",
            vec![b"hello ".to_vec(), b"world".to_vec()],
            true,
        )
        .await;
        let response = client().get(url).send().await.unwrap();
        assert_eq!(
            read_limited(response, 64).await,
            Ok(b"hello world".to_vec())
        );
    }

    #[tokio::test]
    async fn an_endless_chunked_body_stops_at_the_limit() {
        let url = hanging_server(
            "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n",
            vec![vec![b'x'; 40]; 10],
            false,
        )
        .await;
        let response = client().get(url).send().await.unwrap();
        let result = tokio::time::timeout(Duration::from_secs(2), read_limited(response, 100))
            .await
            .expect("returned without waiting for the stream to end");
        assert_eq!(result, Err(BodyError::TooLarge));
    }

    #[tokio::test]
    async fn a_declared_length_above_the_limit_is_refused_before_reading() {
        let url = hanging_server(
            "HTTP/1.1 200 OK\r\nContent-Length: 99999999\r\n\r\n",
            Vec::new(),
            false,
        )
        .await;
        let response = client().get(url).send().await.unwrap();
        let result = tokio::time::timeout(Duration::from_secs(2), read_limited(response, 100))
            .await
            .expect("refused from the header alone");
        assert_eq!(result, Err(BodyError::TooLarge));
    }
}
