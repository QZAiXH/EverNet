use std::net::{Ipv4Addr, Ipv6Addr};

use percent_encoding::percent_decode_str;
use reqwest::{Client, Url, redirect::Policy};
use thiserror::Error;

#[derive(Debug, Error)]
pub enum NetworkError {
    #[error("invalid homeserver URL")]
    InvalidHomeserverUrl,
    #[error("unable to initialize homeserver HTTP client")]
    HttpClient,
}

pub fn validate_homeserver_url(raw: &str) -> Result<(), NetworkError> {
    parse_homeserver_url(raw).map(|_| ())
}

pub(crate) fn parse_homeserver_url(raw: &str) -> Result<Url, NetworkError> {
    let (scheme, authority, host, path) = validate_components(raw)?;
    let url = if path.contains('\\') {
        let escaped_path = path.replace('\\', "%5C");
        Url::parse(&format!("{scheme}://{authority}/{escaped_path}"))
    } else {
        Url::parse(raw)
    }
    .map_err(|_| NetworkError::InvalidHomeserverUrl)?;
    if host.split('.').any(|label| {
        label
            .get(..4)
            .is_some_and(|prefix| prefix.eq_ignore_ascii_case("xn--"))
    }) && url
        .host_str()
        .is_none_or(|canonical| !canonical.eq_ignore_ascii_case(host))
    {
        return Err(NetworkError::InvalidHomeserverUrl);
    }
    Ok(url)
}

fn validate_components(raw: &str) -> Result<(&str, &str, &str, &str), NetworkError> {
    let invalid = NetworkError::InvalidHomeserverUrl;
    if raw.len() > 8 * 1024
        || raw.contains(['?', '#'])
        || raw
            .chars()
            .any(|character| character.is_whitespace() || character.is_control())
    {
        return Err(invalid);
    }

    let (scheme, remainder) = raw
        .split_once("://")
        .ok_or(NetworkError::InvalidHomeserverUrl)?;
    let (authority, path) = remainder.split_once('/').unwrap_or((remainder, ""));
    let host = authority_host(authority).ok_or(NetworkError::InvalidHomeserverUrl)?;
    if !(scheme.eq_ignore_ascii_case("https")
        || scheme.eq_ignore_ascii_case("http")
            && (host.eq_ignore_ascii_case("localhost") || host == "127.0.0.1"))
    {
        return Err(invalid);
    }

    if path.match_indices('%').any(|(index, _)| {
        !path
            .as_bytes()
            .get(index + 1..index + 3)
            .is_some_and(|digits| digits.iter().all(u8::is_ascii_hexdigit))
    }) || percent_decode_str(path)
        .decode_utf8()
        .map_or(true, |decoded| decoded.chars().any(char::is_control))
    {
        return Err(invalid);
    }

    Ok((scheme, authority, host, path))
}

fn authority_host(authority: &str) -> Option<&str> {
    let (host, port) = if let Some(address) = authority.strip_prefix('[') {
        let (address, suffix) = address.split_once(']')?;
        address.parse::<Ipv6Addr>().ok()?;
        let port = if suffix.is_empty() {
            None
        } else {
            Some(suffix.strip_prefix(':')?)
        };
        (&authority[..address.len() + 2], port)
    } else {
        let (host, port) = authority
            .split_once(':')
            .map_or((authority, None), |(host, port)| (host, Some(port)));
        let dns = host.strip_suffix('.').unwrap_or(host);
        if dns.len() > 253
            || !dns.split('.').all(|label| {
                !label.is_empty()
                    && label.len() <= 63
                    && !label.starts_with('-')
                    && !label.ends_with('-')
                    && label
                        .bytes()
                        .all(|byte| byte.is_ascii_alphanumeric() || byte == b'-')
            })
        {
            return None;
        }
        let last = dns.rsplit('.').next()?.to_ascii_lowercase();
        let decimal = last.bytes().all(|byte| byte.is_ascii_digit());
        let hexadecimal = last
            .strip_prefix("0x")
            .is_some_and(|digits| digits.bytes().all(|byte| byte.is_ascii_hexdigit()));
        if decimal || hexadecimal {
            host.parse::<Ipv4Addr>().ok()?;
        }
        (host, port)
    };

    if port.is_some_and(|port| {
        !port.bytes().all(|byte| byte.is_ascii_digit()) || !matches!(port.parse::<u16>(), Ok(1..))
    }) {
        return None;
    }
    Some(host)
}

pub fn controlled_http_client() -> Result<Client, NetworkError> {
    Client::builder()
        .no_proxy()
        .redirect(Policy::custom(|attempt| {
            let target = attempt.url();
            if attempt.previous().len() >= 10
                || validate_homeserver_url(target.as_str()).is_err()
                || target.path().starts_with("/.well-known/")
                || attempt
                    .previous()
                    .iter()
                    .any(|previous| previous.origin() != target.origin())
            {
                attempt.error("homeserver redirect rejected")
            } else {
                attempt.follow()
            }
        }))
        .build()
        .map_err(|_| NetworkError::HttpClient)
}

pub(crate) fn authenticated_http_client() -> Result<Client, NetworkError> {
    Client::builder()
        .no_proxy()
        .redirect(Policy::none())
        .retry(reqwest::retry::never())
        .build()
        .map_err(|_| NetworkError::HttpClient)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::{
        io::{BufRead, BufReader, Write},
        net::{TcpListener, TcpStream},
        time::Duration,
    };

    #[test]
    fn homeserver_url_uses_literal_loopback_and_valid_authorities() {
        for valid in [
            "https://example.com",
            "https://example.com:443/control",
            "https://[2001:db8::1]/control",
            "https://192.0.2.1",
            "http://127.0.0.1:8080/control",
            "http://LOCALHOST/control",
            "HTTPS://xn--bcher-kva.example/%E4%B8%AD",
            "HTTPS://XN--BCHER-KVA.example/%E4%B8%AD",
            "https://xn--fa-hia.example.",
        ] {
            assert!(validate_homeserver_url(valid).is_ok(), "{valid:?}");
        }
        for invalid in [
            "",
            "example.com",
            "ftp://localhost",
            "https:///control",
            "https://user:password@example.com",
            "https://@example.com",
            "http://example.com",
            "http://127.0.0.1.evil.com",
            "http://localhost.",
            "http://127.0.0.2",
            "http://[::1]",
            "http://[::ffff:127.0.0.1]",
            "http://127.1",
            "http://0177.0.0.1",
            "http://2130706433",
            "https://example.com?",
            "https://example.com#",
            "https://example.com?q=value",
            "https://example.com/path#section",
            "https://example.com/\0",
            "https://example.com/%0a",
            " https://example.com",
            "https://example.com:",
            "https://example.com:65536",
            "https://example.com:0",
            "https://-host.example",
            "https://example..com",
            "https://[name]/x",
            "https://2001:db8::1/x",
            "https://[fe80::1%25en0]/x",
            "https://example.com/%xx",
            "https://example.com/%ff",
            "https://example.com\\another",
            "https://matrix.123",
            "https://192.0.2.01",
            "https://0x7f000001",
            "https://192.0.2.1.",
            "https://xn--9.example",
            "https://xn--a.example",
            "https://xn--ab-j1t.example",
        ] {
            assert!(validate_homeserver_url(invalid).is_err(), "{invalid:?}");
        }
        assert_eq!(
            parse_homeserver_url("https://example.com/a\\b")
                .unwrap()
                .path(),
            "/a%5Cb"
        );
    }

    #[tokio::test]
    async fn redirects_stay_on_the_original_origin_and_outside_discovery() {
        for (location, allowed) in [
            ("/next", true),
            ("/next?token=secret", false),
            ("/.well-known/matrix/client", false),
            ("http://example.com/next", false),
        ] {
            let origin = TcpListener::bind("127.0.0.1:0").unwrap();
            let address = origin.local_addr().unwrap();
            let other_origin = TcpListener::bind("127.0.0.1:0").unwrap();
            other_origin.set_nonblocking(true).unwrap();
            let cross_origin = format!("http://{}/next", other_origin.local_addr().unwrap());
            let location = if location == "http://example.com/next" {
                cross_origin
            } else {
                location.to_owned()
            };
            let server = std::thread::spawn(move || {
                let mut request = origin.accept().unwrap().0;
                read_request(&mut request, "/");
                write!(
                    request,
                    "HTTP/1.1 302 Found\r\nLocation: {location}\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
                ).unwrap();
                if allowed {
                    let mut request = origin.accept().unwrap().0;
                    read_request(&mut request, "/next");
                    request
                        .write_all(b"HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
                        .unwrap();
                }
            });
            let result = tokio::time::timeout(
                Duration::from_secs(3),
                controlled_http_client()
                    .unwrap()
                    .get(format!("http://{address}"))
                    .send(),
            )
            .await
            .expect("redirect request timed out");
            if allowed {
                assert_eq!(result.unwrap().status(), reqwest::StatusCode::NO_CONTENT);
            } else {
                assert!(result.unwrap_err().is_redirect());
            }
            server.join().unwrap();
            assert!(
                matches!(other_origin.accept(), Err(err) if err.kind() == std::io::ErrorKind::WouldBlock)
            );
        }
    }

    fn read_request(request: &mut TcpStream, path: &str) {
        request
            .set_read_timeout(Some(Duration::from_secs(3)))
            .unwrap();
        let mut reader = BufReader::new(request);
        let mut line = String::new();
        reader.read_line(&mut line).unwrap();
        assert!(line.starts_with(&format!("GET {path} ")));
        while line != "\r\n" {
            line.clear();
            assert_ne!(reader.read_line(&mut line).unwrap(), 0);
        }
    }
}
