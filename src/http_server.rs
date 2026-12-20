use std::io::{self, BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::sync::Arc;
use std::thread;

use prost::Message;
use serde::de::DeserializeOwned;
use serde::Serialize;

const MAX_BODY: usize = 8 << 20;

#[derive(Clone, Debug)]
pub struct PluginEnv {
    pub plugin_id: String,
    pub node_id: String,
    pub data_dir: String,
    pub kernel_url: String,
    pub internal_token: String,
}

impl PluginEnv {
    pub fn from_process(default_plugin_id: &str) -> Self {
        let plugin_id = std::env::var("VTL_PLUGIN_ID")
            .ok()
            .filter(|s| !s.trim().is_empty())
            .unwrap_or_else(|| default_plugin_id.to_string());
        let node_id = std::env::var("VTL_NODE_ID")
            .ok()
            .filter(|s| !s.trim().is_empty())
            .unwrap_or_else(|| "local".to_string());
        let data_dir = std::env::var("VTL_DATA_DIR").unwrap_or_default();
        let kernel_url = std::env::var("VTL_KERNEL_URL")
            .unwrap_or_default()
            .trim_end_matches('/')
            .to_string();
        let internal_token = std::env::var("VTL_INTERNAL_TOKEN").unwrap_or_default();
        Self {
            plugin_id,
            node_id,
            data_dir,
            kernel_url,
            internal_token,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum WireCodec {
    Json,
    Proto,
}

pub struct RawRequest {
    pub path: String,
    pub codec: WireCodec,
    pub body: Vec<u8>,
}

pub struct RawResponse {
    pub status: u16,
    pub content_type: &'static str,
    pub body: Vec<u8>,
}

#[derive(Debug)]
pub struct ConnectError {
    pub http_status: u16,
    pub code: &'static str,
    pub message: String,
}

impl ConnectError {
    pub fn invalid_argument(msg: impl Into<String>) -> Self {
        Self { http_status: 400, code: "invalid_argument", message: msg.into() }
    }
    pub fn permission_denied(msg: impl Into<String>) -> Self {
        Self { http_status: 403, code: "permission_denied", message: msg.into() }
    }
    pub fn not_found(msg: impl Into<String>) -> Self {
        Self { http_status: 404, code: "not_found", message: msg.into() }
    }
    pub fn failed_precondition(msg: impl Into<String>) -> Self {
        Self { http_status: 412, code: "failed_precondition", message: msg.into() }
    }
    pub fn internal(msg: impl Into<String>) -> Self {
        Self { http_status: 500, code: "internal", message: msg.into() }
    }
    pub fn into_response(self) -> RawResponse {
        let payload = serde_json::json!({
            "code": self.code,
            "message": self.message,
        });
        RawResponse {
            status: self.http_status,
            content_type: "application/json",
            body: payload.to_string().into_bytes(),
        }
    }
}

pub fn decode_req<T: Message + Default + DeserializeOwned>(req: &RawRequest) -> Result<T, ConnectError> {
    match req.codec {
        WireCodec::Proto => T::decode(req.body.as_slice())
            .map_err(|e| ConnectError::invalid_argument(format!("invalid proto body: {e}"))),
        WireCodec::Json => {
            if req.body.is_empty() {
                return Ok(T::default());
            }
            serde_json::from_slice(&req.body)
                .map_err(|e| ConnectError::invalid_argument(format!("invalid json body: {e}")))
        }
    }
}

pub fn encode_resp<T: Message + Serialize>(codec: WireCodec, msg: &T) -> RawResponse {
    match codec {
        WireCodec::Proto => {
            let mut buf = Vec::with_capacity(msg.encoded_len());
            let _ = msg.encode(&mut buf);
            RawResponse {
                status: 200,
                content_type: "application/proto",
                body: buf,
            }
        }
        WireCodec::Json => {
            let body = serde_json::to_vec(msg).unwrap_or_else(|_| b"{}".to_vec());
            RawResponse {
                status: 200,
                content_type: "application/json",
                body,
            }
        }
    }
}

pub fn serve_loopback<F>(env: Arc<PluginEnv>, handler: F) -> io::Result<()>
where
    F: Fn(&RawRequest) -> RawResponse + Send + Sync + 'static,
{
    let handler = Arc::new(handler);
    let listener = TcpListener::bind("127.0.0.1:0")?;
    let addr = listener.local_addr()?;

    println!(
        "{{\"vtl_ready\":true,\"protocol\":\"vantaloom-plugin\",\"transport\":\"loopback-http\",\"addr\":\"{}\"}}",
        addr
    );
    let _ = io::stdout().flush();

    thread::spawn(|| {
        let mut buf = [0u8; 64];
        let mut stdin = io::stdin();
        loop {
            match stdin.read(&mut buf) {
                Ok(0) | Err(_) => std::process::exit(0),
                Ok(_) => {}
            }
        }
    });

    for stream in listener.incoming().flatten() {
        let env = Arc::clone(&env);
        let handler = Arc::clone(&handler);
        thread::spawn(move || handle_conn(stream, &env, &*handler));
    }
    Ok(())
}

fn handle_conn<F>(mut stream: TcpStream, env: &PluginEnv, handler: &F)
where
    F: Fn(&RawRequest) -> RawResponse,
{
    let mut reader = BufReader::new(match stream.try_clone() {
        Ok(s) => s,
        Err(_) => return,
    });
    let mut req_line = String::new();
    if reader.read_line(&mut req_line).unwrap_or(0) == 0 {
        return;
    }
    let mut parts = req_line.split_whitespace();
    let _method = parts.next().unwrap_or("POST");
    let raw_path = parts.next().unwrap_or("/");
    let path = raw_path.split('?').next().unwrap_or(raw_path).to_string();

    let mut content_length: usize = 0;
    let mut chunked = false;
    let mut token = String::new();
    let mut content_type = String::new();

    loop {
        let mut line = String::new();
        if reader.read_line(&mut line).unwrap_or(0) == 0 {
            break;
        }
        let trimmed = line.trim();
        if trimmed.is_empty() {
            break;
        }
        if let Some((k, v)) = trimmed.split_once(':') {
            let k_lower = k.trim().to_ascii_lowercase();
            let v_trim = v.trim();
            match k_lower.as_str() {
                "content-length" => content_length = v_trim.parse().unwrap_or(0),
                "transfer-encoding" => {
                    if v_trim.to_ascii_lowercase().contains("chunked") {
                        chunked = true;
                    }
                }
                "x-vantaloom-internal-token" => token = v_trim.to_string(),
                "content-type" => content_type = v_trim.to_ascii_lowercase(),
                _ => {}
            }
        }
    }

    let body = if chunked {
        read_chunked(&mut reader)
    } else if content_length > 0 && content_length <= MAX_BODY {
        let mut buf = vec![0u8; content_length];
        if reader.read_exact(&mut buf).is_ok() {
            buf
        } else {
            Vec::new()
        }
    } else {
        Vec::new()
    };

    if !env.internal_token.is_empty() && token != env.internal_token {
        let resp = RawResponse {
            status: 401,
            content_type: "application/json",
            body: br#"{"code":"unauthenticated","message":"invalid internal token"}"#.to_vec(),
        };
        write_response(&mut stream, &resp);
        return;
    }

    let codec = if content_type.starts_with("application/proto") {
        WireCodec::Proto
    } else {
        WireCodec::Json
    };

    let req = RawRequest { path, codec, body };
    let resp = handler(&req);
    write_response(&mut stream, &resp);
}

fn read_chunked<R: BufRead>(reader: &mut R) -> Vec<u8> {
    let mut out = Vec::new();
    loop {
        let mut size_line = String::new();
        if reader.read_line(&mut size_line).unwrap_or(0) == 0 {
            break;
        }
        let hex = size_line.trim().split(';').next().unwrap_or("").trim();
        let Ok(n) = usize::from_str_radix(hex, 16) else {
            break;
        };
        if n == 0 {
            let mut trailer = String::new();
            let _ = reader.read_line(&mut trailer);
            break;
        }
        if out.len().saturating_add(n) > MAX_BODY {
            break;
        }
        let mut chunk = vec![0u8; n];
        if reader.read_exact(&mut chunk).is_err() {
            break;
        }
        out.extend_from_slice(&chunk);
        let mut crlf = [0u8; 2];
        let _ = reader.read_exact(&mut crlf);
    }
    out
}

fn write_response(stream: &mut TcpStream, resp: &RawResponse) {
    let reason = match resp.status {
        200 => "OK",
        400 => "Bad Request",
        401 => "Unauthorized",
        403 => "Forbidden",
        404 => "Not Found",
        412 => "Precondition Failed",
        _ => "Internal Server Error",
    };
    let head = format!(
        "HTTP/1.1 {} {}\r\nContent-Type: {}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
        resp.status,
        reason,
        resp.content_type,
        resp.body.len()
    );
    let _ = stream.write_all(head.as_bytes());
    let _ = stream.write_all(&resp.body);
    let _ = stream.flush();
}
