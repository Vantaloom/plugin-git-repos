use std::collections::{HashMap, HashSet};
use std::fs;
use std::io::{self, Read};
use std::path::{Component, Path, PathBuf};
use std::process::{Command, Stdio};
use std::time::{SystemTime, UNIX_EPOCH};

use sha1::{Digest, Sha1};

use crate::proto::*;

pub const GIT_LOG_FORMAT_Z: &str = "%H%x1f%h%x1f%P%x1f%an%x1f%ae%x1f%at%x1f%D%x1f%s%x1f%b";
pub const MAX_SCAN_DEPTH: usize = 3;
pub const MAX_SCAN_REPOS: usize = 64;

pub fn now_unix_ms() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_millis() as i64)
        .unwrap_or(0)
}

fn mod_unix_ns(meta: &fs::Metadata) -> i64 {
    meta.modified()
        .ok()
        .and_then(|t| t.duration_since(UNIX_EPOCH).ok())
        .map(|d| d.as_nanos() as i64)
        .unwrap_or(0)
}

pub fn make_repo_id(abs_path: &str) -> String {
    let cleaned = clean_path_str(abs_path);
    let mut hasher = Sha1::new();
    hasher.update(cleaned.to_lowercase().as_bytes());
    let digest = hasher.finalize();
    let hex4 = format!(
        "{:02x}{:02x}{:02x}{:02x}",
        digest[0], digest[1], digest[2], digest[3]
    );
    let base = Path::new(&cleaned)
        .file_name()
        .and_then(|s| s.to_str())
        .unwrap_or("repo")
        .to_lowercase();
    format!("repo-{base}-{hex4}")
}

pub fn clean_path_str(raw: &str) -> String {
    let p = Path::new(raw);
    let mut out = PathBuf::new();
    for comp in p.components() {
        match comp {
            Component::CurDir => {}
            Component::ParentDir => {
                out.pop();
            }
            other => out.push(other.as_os_str()),
        }
    }
    let s = out.to_string_lossy().to_string();
    if s.is_empty() {
        ".".to_string()
    } else {
        s
    }
}

pub fn abs_path(raw: &str) -> Option<String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return None;
    }
    let p = Path::new(trimmed);
    let full = if p.is_absolute() {
        p.to_path_buf()
    } else {
        std::env::current_dir().ok()?.join(p)
    };
    Some(clean_path_str(&full.to_string_lossy()))
}

pub fn parse_git_remote_url(remote_name: &str, raw_url: &str) -> Option<GitRemoteInfo> {
    let u = raw_url.trim();
    if u.is_empty() {
        return None;
    }
    let mut host = String::new();
    let mut path_part = String::new();

    if let Some(scheme_pos) = u.find("://") {
        let rest = &u[scheme_pos + 3..];
        let (auth_host, path) = match rest.find('/') {
            Some(i) => (&rest[..i], &rest[i + 1..]),
            None => (rest, ""),
        };
        let host_port = auth_host.rsplit('@').next().unwrap_or(auth_host);
        host = host_port.split(':').next().unwrap_or("").to_string();
        path_part = path.trim_matches('/').to_string();
    } else if let Some(colon) = u.find(':') {
        let left = &u[..colon];
        if colon > 0 && !left.contains('/') && !left.contains('\\') {
            host = left.rsplit('@').next().unwrap_or(left).to_string();
            path_part = u[colon + 1..].trim_matches('/').to_string();
        }
    }

    if let Some(stripped) = path_part.strip_suffix(".git") {
        path_part = stripped.to_string();
    }
    if let Some(after_proxy) = path_part.strip_prefix("proxy/") {
        if let Some(slash) = after_proxy.find('/') {
            let cand_host = &after_proxy[..slash];
            let cand_slug = after_proxy[slash + 1..].trim_matches('/');
            if cand_host.contains('.') && !cand_slug.is_empty() {
                host = cand_host.to_string();
                path_part = cand_slug.to_string();
            }
        }
    }

    let host_lower = host.to_lowercase();
    let host_label = if host_lower.contains("github") {
        "GitHub".to_string()
    } else if host_lower.contains("gitlab") {
        "GitLab".to_string()
    } else if host_lower.contains("gitee") {
        "Gitee".to_string()
    } else if host_lower.contains("bitbucket") {
        "Bitbucket".to_string()
    } else if host.is_empty() {
        "自建".to_string()
    } else {
        host
    };

    Some(GitRemoteInfo {
        name: remote_name.to_string(),
        host: host_label,
        slug: path_part,
        url: u.to_string(),
    })
}

#[derive(Debug)]
pub struct GitExecError {
    pub stderr: String,
    pub msg: String,
}

impl GitExecError {
    pub fn is_missing_revision(&self) -> bool {
        let low = self.stderr.to_lowercase();
        if low.contains("not a git repository") {
            return false;
        }
        low.contains("unknown revision")
            || low.contains("bad revision")
            || low.contains("bad object")
            || low.contains("invalid object name")
    }
}

pub fn git_command(git_bin: &str) -> Command {
    let mut cmd = Command::new(git_bin);
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt;
        cmd.creation_flags(0x08000000); // CREATE_NO_WINDOW
    }
    cmd.stdin(Stdio::null())
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("LC_ALL", "C");
    cmd
}

pub fn check_git_installed(git_bin: &str) -> bool {
    git_command(git_bin)
        .arg("--version")
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .status()
        .map(|s| s.success())
        .unwrap_or(false)
}

pub fn run_git(git_bin: &str, repo_dir: &str, args: &[&str]) -> Result<Vec<u8>, GitExecError> {
    let mut cmd = git_command(git_bin);
    cmd.arg("-c").arg("core.quotepath=false").args(args).current_dir(repo_dir);
    let out = cmd.output().map_err(|e| GitExecError {
        stderr: String::new(),
        msg: format!("git {:?}: {e}", args),
    })?;
    if !out.status.success() {
        let stderr = String::from_utf8_lossy(&out.stderr).trim().to_string();
        return Err(GitExecError {
            msg: format!("git {:?}: exit {:?} ({stderr})", args, out.status.code()),
            stderr,
        });
    }
    Ok(out.stdout)
}

pub fn run_git_trim(git_bin: &str, repo_dir: &str, args: &[&str]) -> Option<String> {
    run_git(git_bin, repo_dir, args)
        .ok()
        .map(|b| String::from_utf8_lossy(&b).trim().to_string())
}

pub fn is_safe_ref(r: &str) -> bool {
    if r.is_empty() || r.len() > 128 || r.starts_with('-') {
        return false;
    }
    r.bytes().all(|ch| {
        ch.is_ascii_alphanumeric()
            || matches!(ch, b'_' | b'-' | b'/' | b'.' | b'~' | b'^')
    })
}

pub fn clean_repo_rel_path(repo_abs: &str, rel_path: &str) -> Result<String, &'static str> {
    if rel_path.contains('\0') {
        return Err("git-repos: file path escapes repository root");
    }
    let slash = rel_path.replace('\\', "/");
    let slash = slash.trim_matches('/');
    if slash.is_empty() {
        return Err("git-repos: file path escapes repository root");
    }
    for seg in slash.split('/') {
        if seg.is_empty() || seg == "." || seg == ".." {
            return Err("git-repos: file path escapes repository root");
        }
    }
    let repo_clean = PathBuf::from(clean_path_str(repo_abs));
    let full = PathBuf::from(clean_path_str(
        &repo_clean.join(slash.replace('/', std::path::MAIN_SEPARATOR_STR)).to_string_lossy(),
    ));
    if !full.starts_with(&repo_clean) {
        return Err("git-repos: file path escapes repository root");
    }
    Ok(slash.to_string())
}

pub fn normalize_lf(s: &str) -> (String, u32) {
    let norm = s.replace("\r\n", "\n").replace('\r', "\n");
    let lines = if norm.is_empty() {
        0
    } else {
        let mut c = norm.bytes().filter(|&b| b == b'\n').count() as u32;
        if !norm.ends_with('\n') {
            c += 1;
        }
        c
    };
    (norm, lines)
}

pub fn resolve_git_dirs_pure(repo_path: &str) -> Option<(PathBuf, PathBuf)> {
    if repo_path.trim().is_empty() {
        return None;
    }
    let repo = Path::new(repo_path);
    let dot_git = repo.join(".git");
    let st = fs::metadata(&dot_git).ok()?;
    let git_dir = if st.is_dir() {
        dot_git
    } else {
        let raw = fs::read_to_string(&dot_git).ok()?;
        let after = raw.trim().strip_prefix("gitdir:")?.trim();
        if after.is_empty() {
            return None;
        }
        let gd = Path::new(after);
        let full = if gd.is_absolute() {
            gd.to_path_buf()
        } else {
            repo.join(after)
        };
        let cleaned = PathBuf::from(clean_path_str(&full.to_string_lossy()));
        if !fs::metadata(&cleaned).map(|m| m.is_dir()).unwrap_or(false) {
            return None;
        }
        cleaned
    };

    let mut common_dir = git_dir.clone();
    if let Ok(common_raw) = fs::read_to_string(git_dir.join("commondir")) {
        let cd = common_raw.trim();
        if !cd.is_empty() {
            let p = Path::new(cd);
            let full = if p.is_absolute() {
                p.to_path_buf()
            } else {
                git_dir.join(cd)
            };
            let cleaned = PathBuf::from(clean_path_str(&full.to_string_lossy()));
            if !fs::metadata(&cleaned).map(|m| m.is_dir()).unwrap_or(false) {
                return None;
            }
            common_dir = cleaned;
        }
    }
    Some((git_dir, common_dir))
}

pub fn read_origin_remote_fast(git_bin: &str, repo_dir: &str) -> Option<GitRemoteInfo> {
    if let Some((_, common_dir)) = resolve_git_dirs_pure(repo_dir) {
        if let Ok(raw) = fs::read_to_string(common_dir.join("config")) {
            let mut in_origin = false;
            let mut has_include = false;
            for line in raw.lines() {
                let t = line.trim();
                if t.is_empty() || t.starts_with('#') || t.starts_with(';') {
                    continue;
                }
                if t.starts_with('[') && t.ends_with(']') {
                    let sec = t[1..t.len() - 1].trim().to_lowercase();
                    in_origin = sec == r#"remote "origin""# || sec == "remote 'origin'";
                    if sec.starts_with("include") {
                        has_include = true;
                    }
                    continue;
                }
                if in_origin {
                    if let Some((k, v)) = t.split_once('=') {
                        if k.trim().eq_ignore_ascii_case("url") {
                            let u = v.trim().trim_matches('"');
                            if !u.is_empty() {
                                return parse_git_remote_url("origin", u);
                            }
                        }
                    }
                }
            }
            if !has_include {
                return None;
            }
        }
    }
    run_git_trim(git_bin, repo_dir, &["remote", "get-url", "origin"])
        .and_then(|u| parse_git_remote_url("origin", &u))
}

fn load_repo_root_ignored_dirs(repo_dir: &Path) -> HashSet<String> {
    let mut out = HashSet::new();
    let Ok(raw) = fs::read_to_string(repo_dir.join(".gitignore")) else {
        return out;
    };
    for line in raw.lines() {
        let p = line.trim();
        if p.is_empty() || p.starts_with('#') || p.starts_with('!') {
            continue;
        }
        let p = p
            .trim_start_matches('/')
            .trim_end_matches("/**")
            .trim_end_matches("/*")
            .trim_end_matches('/');
        if !p.is_empty() && !p.contains(['*', '?', '[']) {
            out.insert(p.to_string());
        }
    }
    out
}

fn is_skipped_scan_dir(name: &str) -> bool {
    matches!(
        name,
        ".git"
            | "node_modules"
            | "vendor"
            | ".next"
            | "out"
            | "dist"
            | "target"
            | ".turbo"
            | ".venv"
            | "__pycache__"
            | "bin-cache"
    )
}

pub fn folder_quick_stamp(abs_dir: &str) -> Option<String> {
    let p = Path::new(abs_dir);
    let st = fs::metadata(p).ok()?;
    if !st.is_dir() {
        return None;
    }
    let gi = fs::metadata(p.join(".gitignore")).map(|m| mod_unix_ns(&m)).unwrap_or(0);
    let dg = fs::symlink_metadata(p.join(".git")).map(|m| mod_unix_ns(&m)).unwrap_or(0);
    Some(format!("{}:{}:{}", mod_unix_ns(&st), gi, dg))
}

pub fn scan_folders_depth3(
    git_bin: &str,
    folders: &[GitFolderInput],
) -> (Vec<GitRepoItem>, Vec<String>) {
    let mut repos = Vec::new();
    let mut plain_folders = Vec::new();
    let mut seen_ids = HashSet::new();
    let mut total_found = 0usize;

    for inp in folders {
        let Some(abs_root) = abs_path(&inp.path) else {
            continue;
        };
        let folder_label = if inp.name.is_empty() {
            Path::new(&abs_root)
                .file_name()
                .and_then(|s| s.to_str())
                .unwrap_or("")
                .to_string()
        } else {
            inp.name.clone()
        };
        if !fs::metadata(&abs_root).map(|m| m.is_dir()).unwrap_or(false) {
            if !folder_label.is_empty() {
                plain_folders.push(folder_label);
            }
            continue;
        }

        let mut local_repos = Vec::new();
        walk_scan(
            git_bin,
            Path::new(&abs_root),
            "",
            0,
            &folder_label,
            &inp.workspace_root_id,
            &HashSet::new(),
            &mut total_found,
            &mut local_repos,
        );

        if local_repos.is_empty() {
            if let Some(top_raw) = run_git_trim(git_bin, &abs_root, &["rev-parse", "--show-toplevel"]) {
                let top_abs = clean_path_str(&top_raw);
                if !top_abs.is_empty() {
                    let remote = read_origin_remote_fast(git_bin, &top_abs);
                    let name = Path::new(&top_abs)
                        .file_name()
                        .and_then(|s| s.to_str())
                        .unwrap_or("repo")
                        .to_string();
                    local_repos.push(GitRepoItem {
                        id: make_repo_id(&top_abs),
                        name,
                        path: top_abs,
                        folder: folder_label.clone(),
                        relative: String::new(),
                        remote,
                        workspace_root: inp.workspace_root_id.clone(),
                        node_id: String::new(),
                    });
                }
            }
        }

        local_repos.sort_by(|a, b| a.relative.cmp(&b.relative));
        if local_repos.is_empty() {
            if !folder_label.is_empty() {
                plain_folders.push(folder_label);
            }
        } else {
            for rp in local_repos {
                if seen_ids.insert(rp.id.clone()) {
                    repos.push(rp);
                }
            }
        }
    }

    (repos, plain_folders)
}

#[allow(clippy::too_many_arguments)]
fn walk_scan(
    git_bin: &str,
    cur_abs: &Path,
    rel_slash: &str,
    depth: usize,
    folder_label: &str,
    ws_root_id: &str,
    inherited_ignores: &HashSet<String>,
    total_found: &mut usize,
    local_repos: &mut Vec<GitRepoItem>,
) {
    if *total_found >= MAX_SCAN_REPOS {
        return;
    }

    let mut ignores_owned: Option<HashSet<String>> = None;
    if fs::symlink_metadata(cur_abs.join(".git")).is_ok() {
        let extra = load_repo_root_ignored_dirs(cur_abs);
        if !extra.is_empty() {
            let mut merged = inherited_ignores.clone();
            merged.extend(extra);
            ignores_owned = Some(merged);
        }
        *total_found += 1;
        let abs_str = clean_path_str(&cur_abs.to_string_lossy());
        let remote = read_origin_remote_fast(git_bin, &abs_str);
        let name = cur_abs
            .file_name()
            .and_then(|s| s.to_str())
            .unwrap_or("repo")
            .to_string();
        local_repos.push(GitRepoItem {
            id: make_repo_id(&abs_str),
            name,
            path: abs_str,
            folder: folder_label.to_string(),
            relative: rel_slash.to_string(),
            remote,
            workspace_root: if rel_slash.is_empty() {
                ws_root_id.to_string()
            } else {
                String::new()
            },
            node_id: String::new(),
        });
    }

    if depth >= MAX_SCAN_DEPTH || *total_found >= MAX_SCAN_REPOS {
        return;
    }

    let active_ignores = ignores_owned.as_ref().unwrap_or(inherited_ignores);
    let Ok(rd) = fs::read_dir(cur_abs) else {
        return;
    };
    for ent in rd.flatten() {
        let Ok(ft) = ent.file_type() else { continue };
        if !ft.is_dir() || ft.is_symlink() {
            continue;
        }
        let name = ent.file_name().to_string_lossy().to_string();
        if is_skipped_scan_dir(&name) {
            continue;
        }
        let next_rel = if rel_slash.is_empty() {
            name.clone()
        } else {
            format!("{rel_slash}/{name}")
        };
        if active_ignores.contains(&name) || active_ignores.contains(&next_rel) {
            continue;
        }
        walk_scan(
            git_bin,
            &cur_abs.join(&name),
            &next_rel,
            depth + 1,
            folder_label,
            ws_root_id,
            active_ignores,
            total_found,
            local_repos,
        );
    }
}

pub fn fast_git_ref_disk_stamp(repo_path: &str) -> String {
    let Some((git_dir, common_dir)) = resolve_git_dirs_pure(repo_path) else {
        return String::new();
    };
    let head_path = git_dir.join("HEAD");
    let Ok(head_raw) = fs::read_to_string(&head_path) else {
        return String::new();
    };
    let ref_line = head_raw.trim();
    let mut b = format!("{}#{}|{}", git_dir.display(), common_dir.display(), ref_line);
    append_file_stamp(&mut b, "HEAD", &head_path, false);
    append_file_stamp(&mut b, "index", &git_dir.join("index"), false);
    if let Some(after) = ref_line.strip_prefix("ref:") {
        let ref_rel = after.trim();
        append_file_stamp(&mut b, "headref-gd", &git_dir.join(ref_rel), true);
        if common_dir != git_dir {
            append_file_stamp(&mut b, "headref-cd", &common_dir.join(ref_rel), true);
        }
    }
    append_file_stamp(&mut b, "packed-refs", &common_dir.join("packed-refs"), false);
    if common_dir != git_dir {
        append_file_stamp(&mut b, "wt-packed-refs", &git_dir.join("packed-refs"), false);
        if !walk_ref_subtree(&mut b, &git_dir, "refs", 1024) {
            return String::new();
        }
    }
    for sub in ["refs/heads", "refs/remotes", "refs/tags"] {
        if !walk_ref_subtree(&mut b, &common_dir, sub, 2048) {
            return String::new();
        }
    }
    b
}

fn append_file_stamp(b: &mut String, label: &str, p: &Path, read_small: bool) {
    let Ok(meta) = fs::metadata(p) else { return };
    b.push('|');
    b.push_str(label);
    b.push('=');
    b.push_str(&mod_unix_ns(&meta).to_string());
    b.push(':');
    b.push_str(&meta.len().to_string());
    if read_small && !meta.is_dir() && meta.len() <= 128 {
        if let Ok(raw) = fs::read_to_string(p) {
            b.push(':');
            b.push_str(raw.trim());
        }
    }
}

fn walk_ref_subtree(b: &mut String, base: &Path, rel_root: &str, max_entries: usize) -> bool {
    let target = base.join(rel_root);
    if fs::symlink_metadata(&target).is_err() {
        return true;
    }
    let mut visited = 0usize;
    let mut stack = vec![target];
    while let Some(cur) = stack.pop() {
        visited += 1;
        if visited > max_entries {
            return false;
        }
        let Ok(meta) = fs::metadata(&cur) else { continue };
        if let Ok(rel) = cur.strip_prefix(base) {
            b.push('|');
            b.push_str(&rel.to_string_lossy().replace('\\', "/"));
            b.push('@');
            b.push_str(&mod_unix_ns(&meta).to_string());
            b.push(':');
            b.push_str(&meta.len().to_string());
            if !meta.is_dir() && meta.len() <= 128 && visited <= 512 {
                if let Ok(raw) = fs::read_to_string(&cur) {
                    b.push(':');
                    b.push_str(raw.trim());
                }
            }
        }
        if meta.is_dir() {
            if let Ok(rd) = fs::read_dir(&cur) {
                let mut children: Vec<PathBuf> = rd.flatten().map(|e| e.path()).collect();
                children.sort();
                for c in children {
                    stack.push(c);
                }
            }
        }
    }
    true
}

pub struct CommitArena {
    pub head_sig: String,
    pub commits: Vec<GitCommitItem>,
    pub by_hash: HashMap<String, usize>,
}

fn classify_author(name: &str, email: &str) -> i32 {
    let nl = name.to_lowercase();
    let el = email.to_lowercase();
    if nl.contains("claude")
        || nl.contains("gemini")
        || nl.contains("antigravity")
        || nl.contains("vantaloom")
        || nl.contains("[bot]")
        || el.contains("bot@")
        || el.contains("noreply@anthropic")
        || el.contains("vantaloom")
    {
        AUTHOR_AGENT
    } else {
        AUTHOR_HUMAN
    }
}

pub fn parse_decorate_refs(dec: &str) -> Vec<GitRefItem> {
    let mut out = Vec::new();
    for raw in dec.split(',') {
        let tok = raw.trim();
        if tok.is_empty() || tok == "HEAD" || tok.ends_with("/HEAD") {
            continue;
        }
        if let Some(after) = tok.strip_prefix("HEAD -> ") {
            let branch = after.trim();
            if !branch.is_empty() {
                out.push(GitRefItem {
                    kind: REF_BRANCH,
                    name: branch.to_string(),
                    current: true,
                });
            }
            continue;
        }
        if let Some(after) = tok.strip_prefix("tag: ") {
            let tag = after.trim();
            if !tag.is_empty() {
                out.push(GitRefItem {
                    kind: REF_TAG,
                    name: tag.to_string(),
                    current: false,
                });
            }
            continue;
        }
        if tok.contains('/') {
            out.push(GitRefItem {
                kind: REF_REMOTE,
                name: tok.to_string(),
                current: false,
            });
        } else {
            out.push(GitRefItem {
                kind: REF_BRANCH,
                name: tok.to_string(),
                current: false,
            });
        }
    }
    out
}

pub fn parse_git_log_z<R: Read>(mut reader: R, head_sig: String) -> io::Result<CommitArena> {
    let mut commits = Vec::new();
    let mut by_hash = HashMap::new();
    let mut buf = [0u8; 64 * 1024];
    let mut carry = Vec::new();

    let mut process = |rec: &[u8]| {
        let mut s = rec;
        while let Some(&first) = s.first() {
            if first == b'\n' || first == b'\r' {
                s = &s[1..];
            } else {
                break;
            }
        }
        if s.is_empty() {
            return;
        }
        let mut fields: [&[u8]; 9] = [&[]; 9];
        let mut f_idx = 0;
        let mut start = 0;
        for (i, &b) in s.iter().enumerate() {
            if b == 0x1F && f_idx < 8 {
                fields[f_idx] = &s[start..i];
                f_idx += 1;
                start = i + 1;
            }
        }
        if f_idx < 8 {
            return;
        }
        let body_raw = String::from_utf8_lossy(&s[start..])
            .trim_end_matches(['\r', '\n', ' '])
            .to_string();
        let hash = String::from_utf8_lossy(fields[0]).to_string();
        if hash.is_empty() {
            return;
        }
        let short_hash = String::from_utf8_lossy(fields[1]).to_string();
        let parents: Vec<String> = String::from_utf8_lossy(fields[2])
            .split_whitespace()
            .map(|p| p.to_string())
            .collect();
        let author_name = String::from_utf8_lossy(fields[3]).to_string();
        let author_email = String::from_utf8_lossy(fields[4]).to_string();
        let sec: i64 = String::from_utf8_lossy(fields[5]).trim().parse().unwrap_or(0);
        let dec = String::from_utf8_lossy(fields[6]);
        let (subject, _) = normalize_lf(&String::from_utf8_lossy(fields[7]));
        let (body, _) = normalize_lf(&body_raw);
        let kind = classify_author(&author_name, &author_email);
        let refs = if dec.is_empty() {
            Vec::new()
        } else {
            parse_decorate_refs(&dec)
        };
        let idx = commits.len();
        by_hash.insert(hash.clone(), idx);
        commits.push(GitCommitItem {
            hash,
            short_hash,
            parents,
            author: Some(GitPersonInfo {
                name: author_name,
                email: author_email,
                kind,
            }),
            at_unix_ms: sec * 1000,
            subject,
            body,
            refs,
        });
    };

    loop {
        let n = reader.read(&mut buf)?;
        if n == 0 {
            if !carry.is_empty() {
                process(&carry);
            }
            break;
        }
        let mut chunk = &buf[..n];
        if !carry.is_empty() {
            if let Some(nul) = chunk.iter().position(|&b| b == 0) {
                carry.extend_from_slice(&chunk[..nul]);
                process(&carry);
                carry.clear();
                chunk = &chunk[nul + 1..];
            } else {
                carry.extend_from_slice(chunk);
                continue;
            }
        }
        while !chunk.is_empty() {
            if let Some(nul) = chunk.iter().position(|&b| b == 0) {
                process(&chunk[..nul]);
                chunk = &chunk[nul + 1..];
            } else {
                carry.extend_from_slice(chunk);
                break;
            }
        }
    }

    Ok(CommitArena {
        head_sig,
        commits,
        by_hash,
    })
}

pub fn apply_numstat_items(raw: &[u8], dst: &mut HashMap<String, GitFileChangeItem>) {
    let tokens: Vec<&[u8]> = raw.split(|&b| b == 0).collect();
    let mut i = 0;
    while i < tokens.len() {
        let tok = String::from_utf8_lossy(tokens[i]);
        if !tok.is_empty() {
            let parts: Vec<&str> = tok.splitn(3, '\t').collect();
            if parts.len() >= 3 {
                let is_bin = parts[0] == "-" || parts[1] == "-";
                let adds: u32 = parts[0].parse().unwrap_or(0);
                let dels: u32 = parts[1].parse().unwrap_or(0);
                let p = if parts[2].is_empty() && i + 2 < tokens.len() {
                    let next = String::from_utf8_lossy(tokens[i + 2]).replace('\\', "/");
                    i += 2;
                    next
                } else {
                    parts[2].replace('\\', "/")
                };
                if let Some(item) = dst.get_mut(&p) {
                    item.additions = adds;
                    item.deletions = dels;
                    item.binary = is_bin;
                }
            }
        }
        i += 1;
    }
}

pub fn parse_ahead_behind(track: &str) -> (u32, u32) {
    let mut ahead = 0u32;
    let mut behind = 0u32;
    for seg in track.split(',') {
        let s = seg.trim();
        if let Some(after) = s.strip_prefix("ahead ") {
            ahead = after.trim().parse().unwrap_or(0);
        } else if let Some(after) = s.strip_prefix("behind ") {
            behind = after.trim().parse().unwrap_or(0);
        }
    }
    (ahead, behind)
}

pub fn paginate_range(total: usize, page: Option<&PageRequest>, default_limit: usize) -> (usize, usize, PageMeta) {
    let mut limit = if default_limit == 0 { total } else { default_limit };
    let mut start = 0usize;
    if let Some(p) = page {
        if p.limit > 0 {
            limit = p.limit as usize;
        }
        if !p.cursor.is_empty() {
            if let Ok(parsed) = p.cursor.parse::<usize>() {
                start = parsed;
            }
        }
    }
    if start > total {
        start = total;
    }
    let mut end = start.saturating_add(limit);
    let (has_more, next_cursor) = if end < total {
        (true, end.to_string())
    } else {
        end = total;
        (false, String::new())
    };
    (
        start,
        end,
        PageMeta {
            next_cursor,
            prev_cursor: String::new(),
            has_more,
            has_earlier: start > 0,
            total_count: total as u64,
        },
    )
}
