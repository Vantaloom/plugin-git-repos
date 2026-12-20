mod git_ops;
mod http_server;
mod proto;

use std::collections::{HashMap, HashSet};
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Stdio;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, RwLock};

use serde::{Deserialize, Serialize};

use crate::git_ops::*;
use crate::http_server::*;
use crate::proto::*;

const PLUGIN_ID: &str = "builtin.git-repos";
const SVC_PREFIX: &str = "/vantaloom.plugins.git_repos.v1.GitReposService/";

struct TrackedRepo {
    item: GitRepoItem,
    last_disk_stamp: String,
    arena: Option<CommitArena>,
}

#[derive(Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
struct PersistedScanStore {
    #[serde(default)]
    folders: HashMap<String, PersistedFolderScan>,
}

#[derive(Clone, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
struct PersistedFolderScan {
    stamp: String,
    scanned_at_ms: i64,
    #[serde(default)]
    repos: Vec<PersistedRepo>,
}

#[derive(Clone, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
struct PersistedRepo {
    id: String,
    name: String,
    path: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    relative: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    remote: Option<GitRemoteInfo>,
}

struct ScanCacheEntry {
    at_ms: i64,
    resp: ScanGitReposResponse,
}

struct GitReposApp {
    git_bin: String,
    node_id: String,
    data_dir: String,
    git_available: AtomicBool,
    repos: RwLock<HashMap<String, Arc<Mutex<TrackedRepo>>>>,
    scan_cache: Mutex<HashMap<String, ScanCacheEntry>>,
}

impl GitReposApp {
    fn new(env: &PluginEnv) -> Self {
        Self {
            git_bin: "git".to_string(),
            node_id: env.node_id.clone(),
            data_dir: env.data_dir.clone(),
            git_available: AtomicBool::new(false),
            repos: RwLock::new(HashMap::new()),
            scan_cache: Mutex::new(HashMap::new()),
        }
    }

    fn git_installed(&self) -> bool {
        if self.git_available.load(Ordering::Relaxed) {
            return true;
        }
        if check_git_installed(&self.git_bin) {
            self.git_available.store(true, Ordering::Relaxed);
            return true;
        }
        false
    }

    fn disk_cache_path(&self) -> Option<PathBuf> {
        if self.data_dir.trim().is_empty() {
            return None;
        }
        Some(Path::new(&self.data_dir).join("config").join("git-scan-cache.json"))
    }

    fn try_load_disk_cache(&self, inputs: &[GitFolderInput]) -> Option<ScanGitReposResponse> {
        let path = self.disk_cache_path()?;
        let raw = fs::read_to_string(path).ok()?;
        let store: PersistedScanStore = serde_json::from_str(&raw).ok()?;
        if store.folders.is_empty() {
            return None;
        }
        let mut repos = Vec::new();
        let mut plain = Vec::new();
        let mut seen = HashSet::new();
        let mut latest_ms = 0i64;

        for inp in inputs {
            let abs_root = abs_path(&inp.path)?;
            let stamp = folder_quick_stamp(&abs_root)?;
            let entry = store.folders.get(&abs_root.to_lowercase())?;
            if entry.stamp != stamp {
                return None;
            }
            if entry.scanned_at_ms > latest_ms {
                latest_ms = entry.scanned_at_ms;
            }
            let folder_label = if inp.name.is_empty() {
                Path::new(&abs_root)
                    .file_name()
                    .and_then(|s| s.to_str())
                    .unwrap_or("")
                    .to_string()
            } else {
                inp.name.clone()
            };
            if entry.repos.is_empty() {
                if !folder_label.is_empty() {
                    plain.push(folder_label);
                }
                continue;
            }
            for pr in &entry.repos {
                if fs::symlink_metadata(Path::new(&pr.path).join(".git")).is_err() {
                    return None;
                }
                if !seen.insert(pr.id.clone()) {
                    continue;
                }
                repos.push(GitRepoItem {
                    id: pr.id.clone(),
                    name: pr.name.clone(),
                    path: pr.path.clone(),
                    folder: folder_label.clone(),
                    relative: pr.relative.clone(),
                    remote: pr.remote.clone(),
                    workspace_root: if pr.relative.is_empty() {
                        inp.workspace_root_id.clone()
                    } else {
                        String::new()
                    },
                    node_id: self.node_id.clone(),
                });
            }
        }
        Some(ScanGitReposResponse {
            state: SCAN_STATE_READY,
            repos,
            plain_folders: plain,
            scanned_at_unix_ms: latest_ms,
            error_message: String::new(),
        })
    }

    fn save_disk_cache(&self, inputs: &[GitFolderInput], repos: &[GitRepoItem], now_ms: i64) {
        let Some(path) = self.disk_cache_path() else {
            return;
        };
        let mut store: PersistedScanStore = fs::read_to_string(&path)
            .ok()
            .and_then(|s| serde_json::from_str(&s).ok())
            .unwrap_or_default();
        for inp in inputs {
            let Some(abs_root) = abs_path(&inp.path) else {
                continue;
            };
            let Some(stamp) = folder_quick_stamp(&abs_root) else {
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
            let abs_low = abs_root.to_lowercase();
            let list: Vec<PersistedRepo> = repos
                .iter()
                .filter(|rp| rp.folder == folder_label || rp.path.to_lowercase().starts_with(&abs_low))
                .map(|rp| PersistedRepo {
                    id: rp.id.clone(),
                    name: rp.name.clone(),
                    path: rp.path.clone(),
                    relative: rp.relative.clone(),
                    remote: rp.remote.clone(),
                })
                .collect();
            store.folders.insert(
                abs_low,
                PersistedFolderScan {
                    stamp,
                    scanned_at_ms: now_ms,
                    repos: list,
                },
            );
        }
        if let Some(parent) = path.parent() {
            let _ = fs::create_dir_all(parent);
        }
        if let Ok(raw) = serde_json::to_vec_pretty(&store) {
            let tmp = path.with_extension("json.tmp");
            if fs::write(&tmp, raw).is_ok() {
                let _ = fs::rename(&tmp, &path);
            }
        }
    }

    fn register_repos(&self, items: &[GitRepoItem]) {
        let mut map = self.repos.write().unwrap();
        for it in items {
            if let Some(existing) = map.get(&it.id) {
                existing.lock().unwrap().item = it.clone();
            } else {
                map.insert(
                    it.id.clone(),
                    Arc::new(Mutex::new(TrackedRepo {
                        item: it.clone(),
                        last_disk_stamp: String::new(),
                        arena: None,
                    })),
                );
            }
        }
    }

    fn get_repo(&self, repo_id: &str) -> Result<Arc<Mutex<TrackedRepo>>, ConnectError> {
        self.repos
            .read()
            .unwrap()
            .get(repo_id)
            .cloned()
            .ok_or_else(|| ConnectError::not_found("git-repos: repository not registered"))
    }

    fn ensure_arena(&self, tr: &mut TrackedRepo) -> Result<(), ConnectError> {
        let repo_path = tr.item.path.clone();
        let disk_stamp = fast_git_ref_disk_stamp(&repo_path);
        if tr.arena.is_some() && !disk_stamp.is_empty() && disk_stamp == tr.last_disk_stamp {
            return Ok(());
        }

        let refs_out = run_git(
            &self.git_bin,
            &repo_path,
            &["for-each-ref", "--format=%(refname)=%(objectname)", "refs/heads", "refs/remotes", "refs/tags"],
        )
        .map_err(map_git_err)?;
        let head = run_git_trim(&self.git_bin, &repo_path, &["rev-parse", "--verify", "HEAD"])
            .unwrap_or_default();
        let sig = format!("{head}\n{}", String::from_utf8_lossy(&refs_out));
        if let Some(ref existing) = tr.arena {
            if existing.head_sig == sig && !sig.is_empty() {
                tr.last_disk_stamp = disk_stamp;
                return Ok(());
            }
        }

        let mut child = git_command(&self.git_bin)
            .args([
                "-c",
                "core.quotepath=false",
                "log",
                "--all",
                "--topo-order",
                "-z",
                &format!("--format={GIT_LOG_FORMAT_Z}"),
            ])
            .current_dir(&repo_path)
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()
            .map_err(|e| ConnectError::internal(format!("spawn git log: {e}")))?;

        let stdout = child.stdout.take().ok_or_else(|| ConnectError::internal("missing stdout"))?;
        let arena = parse_git_log_z(stdout, sig)
            .map_err(|e| ConnectError::internal(format!("parse git log stream: {e}")))?;
        let status = child
            .wait()
            .map_err(|e| ConnectError::internal(format!("wait git log: {e}")))?;
        if !status.success() {
            // Empty/unborn repo: git log exits 128 ("does not have any commits yet")
            if arena.commits.is_empty() {
                tr.arena = Some(arena);
                tr.last_disk_stamp = disk_stamp;
                return Ok(());
            }
            return Err(ConnectError::internal("git log failed"));
        }
        tr.arena = Some(arena);
        tr.last_disk_stamp = disk_stamp;
        Ok(())
    }

    fn handle(&self, req: &RawRequest) -> RawResponse {
        let Some(method) = req.path.strip_prefix(SVC_PREFIX) else {
            return ConnectError::not_found(format!("unknown route: {}", req.path)).into_response();
        };
        let res = match method {
            "ScanGitRepos" => decode_req::<ScanGitReposRequest>(req)
                .and_then(|r| self.scan_git_repos(r))
                .map(|m| encode_resp(req.codec, &m)),
            "GetGitStatus" => decode_req::<GetGitStatusRequest>(req)
                .and_then(|r| self.get_git_status(r))
                .map(|m| encode_resp(req.codec, &m)),
            "ListGitCommits" => decode_req::<ListGitCommitsRequest>(req)
                .and_then(|r| self.list_git_commits(r))
                .map(|m| encode_resp(req.codec, &m)),
            "ListGitBranches" => decode_req::<ListGitBranchesRequest>(req)
                .and_then(|r| self.list_git_branches(r))
                .map(|m| encode_resp(req.codec, &m)),
            "GetGitCommit" => decode_req::<GetGitCommitRequest>(req)
                .and_then(|r| self.get_git_commit(r))
                .map(|m| encode_resp(req.codec, &m)),
            "GetGitCommitDiff" => decode_req::<GetGitCommitDiffRequest>(req)
                .and_then(|r| self.get_git_commit_diff(r))
                .map(|m| encode_resp(req.codec, &m)),
            "GetGitWorkingDiff" => decode_req::<GetGitWorkingDiffRequest>(req)
                .and_then(|r| self.get_git_working_diff(r))
                .map(|m| encode_resp(req.codec, &m)),
            _ => Err(ConnectError::not_found(format!("unknown method: {method}"))),
        };
        match res {
            Ok(r) => r,
            Err(e) => e.into_response(),
        }
    }

    fn scan_git_repos(&self, req: ScanGitReposRequest) -> Result<ScanGitReposResponse, ConnectError> {
        if !self.git_installed() {
            return Ok(ScanGitReposResponse {
                state: SCAN_STATE_NO_GIT,
                scanned_at_unix_ms: now_unix_ms(),
                ..Default::default()
            });
        }
        let inputs: Vec<GitFolderInput> = req
            .folders
            .into_iter()
            .filter(|f| !f.path.trim().is_empty())
            .collect();
        if inputs.is_empty() {
            return Ok(ScanGitReposResponse {
                state: SCAN_STATE_READY,
                scanned_at_unix_ms: now_unix_ms(),
                ..Default::default()
            });
        }

        let scan_key: String = inputs
            .iter()
            .map(|f| format!("{}:{};", f.workspace_root_id, f.path))
            .collect();

        if !req.force_rescan {
            let cache = self.scan_cache.lock().unwrap();
            if let Some(entry) = cache.get(&scan_key) {
                if now_unix_ms() - entry.at_ms < 2500 {
                    return Ok(entry.resp.clone());
                }
            }
        }

        if !req.force_rescan {
            if let Some(disk_resp) = self.try_load_disk_cache(&inputs) {
                self.register_repos(&disk_resp.repos);
                self.scan_cache.lock().unwrap().insert(
                    scan_key,
                    ScanCacheEntry {
                        at_ms: now_unix_ms(),
                        resp: disk_resp.clone(),
                    },
                );
                return Ok(disk_resp);
            }
        }

        let (mut repos, plain_folders) = scan_folders_depth3(&self.git_bin, &inputs);
        for rp in &mut repos {
            rp.node_id = self.node_id.clone();
        }
        self.register_repos(&repos);
        let now_ms = now_unix_ms();
        let resp = ScanGitReposResponse {
            state: SCAN_STATE_READY,
            repos: repos.clone(),
            plain_folders,
            scanned_at_unix_ms: now_ms,
            error_message: String::new(),
        };
        self.save_disk_cache(&inputs, &repos, now_ms);
        self.scan_cache.lock().unwrap().insert(
            scan_key,
            ScanCacheEntry {
                at_ms: now_ms,
                resp: resp.clone(),
            },
        );
        Ok(resp)
    }

    fn get_git_status(&self, req: GetGitStatusRequest) -> Result<GetGitStatusResponse, ConnectError> {
        let tr = self.get_repo(&req.repo_id)?;
        let repo_path = tr.lock().unwrap().item.path.clone();
        let meta = match fs::metadata(&repo_path) {
            Ok(m) => m,
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
                return Ok(GetGitStatusResponse {
                    exists: false,
                    ..Default::default()
                });
            }
            Err(e) => return Err(ConnectError::internal(e.to_string())),
        };
        if !meta.is_dir() {
            return Err(ConnectError::failed_precondition(format!(
                "repository path is not a directory: {repo_path}"
            )));
        }

        let gd_raw = run_git(&self.git_bin, &repo_path, &["rev-parse", "--git-dir"]).map_err(map_git_err)?;
        let gd_str = String::from_utf8_lossy(&gd_raw).trim().to_string();
        let git_dir = if Path::new(&gd_str).is_absolute() {
            PathBuf::from(gd_str)
        } else {
            Path::new(&repo_path).join(gd_str)
        };

        let head = run_git_trim(&self.git_bin, &repo_path, &["rev-parse", "--verify", "HEAD"])
            .unwrap_or_default();
        let branch = run_git_trim(&self.git_bin, &repo_path, &["symbolic-ref", "--quiet", "--short", "HEAD"])
            .unwrap_or_default();
        let head_tag = if branch.is_empty() && !head.is_empty() {
            run_git_trim(&self.git_bin, &repo_path, &["describe", "--exact-match", "--tags", "HEAD"])
                .unwrap_or_default()
        } else {
            String::new()
        };

        let mut default_branch = "main".to_string();
        if let Some(r) = run_git_trim(
            &self.git_bin,
            &repo_path,
            &["symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"],
        ) {
            default_branch = r.strip_prefix("origin/").unwrap_or(&r).to_string();
        } else if run_git(&self.git_bin, &repo_path, &["show-ref", "--verify", "--quiet", "refs/heads/main"]).is_err()
            && run_git(&self.git_bin, &repo_path, &["show-ref", "--verify", "--quiet", "refs/heads/master"]).is_ok()
        {
            default_branch = "master".to_string();
        }

        let mut upstream = String::new();
        let mut unpushed = Vec::new();
        let mut incoming = Vec::new();
        if !branch.is_empty() && !head.is_empty() {
            if let Some(up) = run_git_trim(
                &self.git_bin,
                &repo_path,
                &["rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"],
            ) {
                if !up.is_empty() {
                    upstream = up.clone();
                    let up_range = format!("{up}..HEAD");
                    let in_range = format!("HEAD..{up}");
                    let up_out = run_git(&self.git_bin, &repo_path, &["rev-list", &up_range]).map_err(map_git_err)?;
                    let in_out = run_git(&self.git_bin, &repo_path, &["rev-list", &in_range]).map_err(map_git_err)?;
                    unpushed = split_non_empty_lines(&up_out);
                    incoming = split_non_empty_lines(&in_out);
                }
            }
        }

        let mut base = String::new();
        if !branch.is_empty() && branch != default_branch {
            if let Ok(rf) = run_git(&self.git_bin, &repo_path, &["reflog", "show", "--format=%gs", &branch]) {
                let lines = split_non_empty_lines(&rf);
                if let Some(last) = lines.last() {
                    if let Some(after) = last.strip_prefix("branch: Created from ") {
                        if after != "HEAD" {
                            base = after.trim().strip_prefix("refs/heads/").unwrap_or(after.trim()).to_string();
                        }
                    }
                }
            }
        }

        let changes = collect_working_changes(&self.git_bin, &repo_path, !head.is_empty())?;
        let operation = detect_ongoing_operation(&self.git_bin, &repo_path, &git_dir)?;

        Ok(GetGitStatusResponse {
            exists: true,
            branch,
            head,
            head_tag,
            upstream,
            ahead: unpushed.len() as u32,
            behind: incoming.len() as u32,
            unpushed,
            incoming,
            default_branch,
            base,
            changes,
            operation,
        })
    }

    fn list_git_commits(&self, req: ListGitCommitsRequest) -> Result<ListGitCommitsResponse, ConnectError> {
        let tr = self.get_repo(&req.repo_id)?;
        let mut guard = tr.lock().unwrap();
        self.ensure_arena(&mut guard)?;
        let arena = guard.arena.as_ref().unwrap();
        let (start, end, meta) = paginate_range(arena.commits.len(), req.page.as_ref(), 200);
        Ok(ListGitCommitsResponse {
            page_meta: Some(meta),
            commits: arena.commits[start..end].to_vec(),
        })
    }

    fn list_git_branches(&self, req: ListGitBranchesRequest) -> Result<ListGitBranchesResponse, ConnectError> {
        let tr = self.get_repo(&req.repo_id)?;
        let repo_path = tr.lock().unwrap().item.path.clone();
        let fmt_spec = "%(refname)%00%(refname:short)%00%(objectname)%00%(committerdate:unix)%00%(upstream:short)%00%(upstream:track,nobracket)%00%(HEAD)";
        let raw = run_git(
            &self.git_bin,
            &repo_path,
            &["for-each-ref", "--sort=-committerdate", &format!("--format={fmt_spec}"), "refs/heads", "refs/remotes"],
        )
        .map_err(map_git_err)?;

        let mut local_branches = Vec::new();
        let mut local_names = HashSet::new();
        let mut remotes = Vec::new();

        for line in raw.split(|&b| b == b'\n') {
            let line = line.strip_suffix(b"\r").unwrap_or(line);
            if line.is_empty() {
                continue;
            }
            let cols: Vec<&[u8]> = line.split(|&b| b == 0).collect();
            if cols.len() < 7 {
                continue;
            }
            let full_ref = String::from_utf8_lossy(cols[0]).to_string();
            let short_ref = String::from_utf8_lossy(cols[1]).to_string();
            let tip = String::from_utf8_lossy(cols[2]).to_string();
            let sec: i64 = String::from_utf8_lossy(cols[3]).parse().unwrap_or(0);
            let upstream = String::from_utf8_lossy(cols[4]).to_string();
            let track = String::from_utf8_lossy(cols[5]).to_string();
            let is_head = cols[6] == b"*";

            if full_ref.starts_with("refs/heads/") {
                local_names.insert(short_ref.clone());
                let (ahead, behind) = parse_ahead_behind(&track);
                local_branches.push(GitBranchItem {
                    name: short_ref,
                    current: is_head,
                    upstream,
                    ahead,
                    behind,
                    tip,
                    at_unix_ms: sec * 1000,
                    remote_only: false,
                });
            } else if full_ref.starts_with("refs/remotes/") {
                if full_ref.ends_with("/HEAD") || !short_ref.contains('/') {
                    continue;
                }
                if let Some(slash) = short_ref.find('/') {
                    remotes.push((short_ref.clone(), short_ref[slash + 1..].to_string(), tip, sec * 1000));
                }
            }
        }

        local_branches.sort_by(|a, b| b.current.cmp(&a.current));
        let mut all = local_branches;
        for (short_name, branch_key, tip, at_ms) in remotes {
            if !local_names.contains(&branch_key) {
                all.push(GitBranchItem {
                    name: short_name,
                    current: false,
                    upstream: String::new(),
                    ahead: 0,
                    behind: 0,
                    tip,
                    at_unix_ms: at_ms,
                    remote_only: true,
                });
            }
        }

        let (start, end, meta) = paginate_range(all.len(), req.page.as_ref(), 500);
        Ok(ListGitBranchesResponse {
            page_meta: Some(meta),
            branches: all[start..end].to_vec(),
        })
    }

    fn get_git_commit(&self, req: GetGitCommitRequest) -> Result<GetGitCommitResponse, ConnectError> {
        let tr = self.get_repo(&req.repo_id)?;
        let hash = req.hash.trim();
        if !is_safe_ref(hash) {
            return Err(ConnectError::invalid_argument("git-repos: invalid or unsafe git revision"));
        }
        let mut guard = tr.lock().unwrap();
        let repo_path = guard.item.path.clone();
        self.ensure_arena(&mut guard)?;
        let mut commit_item = guard
            .arena
            .as_ref()
            .and_then(|a| a.by_hash.get(hash).map(|&idx| a.commits[idx].clone()));
        drop(guard);

        if commit_item.is_none() {
            match run_git(
                &self.git_bin,
                &repo_path,
                &["show", "-s", "-z", &format!("--format={GIT_LOG_FORMAT_Z}"), hash],
            ) {
                Ok(raw) => {
                    let tmp = parse_git_log_z(raw.as_slice(), String::new())
                        .map_err(|e| ConnectError::internal(e.to_string()))?;
                    if tmp.commits.is_empty() {
                        return Ok(GetGitCommitResponse { exists: false, ..Default::default() });
                    }
                    commit_item = Some(tmp.commits[0].clone());
                }
                Err(e) if e.is_missing_revision() => {
                    return Ok(GetGitCommitResponse { exists: false, ..Default::default() });
                }
                Err(e) => return Err(map_git_err(e)),
            }
        }

        let mut by_path: HashMap<String, GitFileChangeItem> = HashMap::new();
        let ns_out = run_git(
            &self.git_bin,
            &repo_path,
            &["diff-tree", "--root", "--no-commit-id", "--name-status", "-r", "-M", "-z", hash],
        )
        .map_err(map_git_err)?;
        let tokens: Vec<&[u8]> = ns_out.split(|&b| b == 0).collect();
        let mut i = 0;
        while i < tokens.len() {
            let code = String::from_utf8_lossy(tokens[i]);
            if code.is_empty() || i + 1 >= tokens.len() {
                i += 1;
                continue;
            }
            match code.as_bytes()[0] {
                b'R' | b'C' => {
                    if i + 2 >= tokens.len() {
                        break;
                    }
                    let old_p = String::from_utf8_lossy(tokens[i + 1]).replace('\\', "/");
                    let new_p = String::from_utf8_lossy(tokens[i + 2]).replace('\\', "/");
                    i += 2;
                    by_path.insert(
                        new_p.clone(),
                        GitFileChangeItem {
                            path: new_p,
                            status: CHANGE_RENAMED,
                            old_path: old_p,
                            ..Default::default()
                        },
                    );
                }
                b'A' => {
                    let p = String::from_utf8_lossy(tokens[i + 1]).replace('\\', "/");
                    i += 1;
                    by_path.insert(
                        p.clone(),
                        GitFileChangeItem { path: p, status: CHANGE_ADDED, ..Default::default() },
                    );
                }
                b'D' => {
                    let p = String::from_utf8_lossy(tokens[i + 1]).replace('\\', "/");
                    i += 1;
                    by_path.insert(
                        p.clone(),
                        GitFileChangeItem { path: p, status: CHANGE_DELETED, ..Default::default() },
                    );
                }
                _ => {
                    let p = String::from_utf8_lossy(tokens[i + 1]).replace('\\', "/");
                    i += 1;
                    by_path.insert(
                        p.clone(),
                        GitFileChangeItem { path: p, status: CHANGE_MODIFIED, ..Default::default() },
                    );
                }
            }
            i += 1;
        }

        let num_out = run_git(
            &self.git_bin,
            &repo_path,
            &["diff-tree", "--root", "--no-commit-id", "--numstat", "-r", "-M", "-z", hash],
        )
        .map_err(map_git_err)?;
        apply_numstat_items(&num_out, &mut by_path);

        let mut files: Vec<GitFileChangeItem> = by_path.into_values().collect();
        files.sort_by(|a, b| a.path.cmp(&b.path));
        Ok(GetGitCommitResponse {
            exists: true,
            commit: commit_item,
            files,
        })
    }

    fn get_git_commit_diff(&self, req: GetGitCommitDiffRequest) -> Result<GetGitCommitDiffResponse, ConnectError> {
        let tr = self.get_repo(&req.repo_id)?;
        let hash = req.hash.trim();
        if !is_safe_ref(hash) {
            return Err(ConnectError::invalid_argument("git-repos: invalid or unsafe git revision"));
        }
        let repo_path = tr.lock().unwrap().item.path.clone();
        let clean_rel = clean_repo_rel_path(&repo_path, &req.path)
            .map_err(ConnectError::permission_denied)?;

        let out = run_git(
            &self.git_bin,
            &repo_path,
            &["show", "--root", "--format=", hash, "--", &clean_rel],
        )
        .map_err(map_git_err)?;
        if out.is_empty() {
            return Ok(GetGitCommitDiffResponse { exists: false, ..Default::default() });
        }
        let s = String::from_utf8_lossy(&out);
        if s.contains("\nBinary files ") || s.starts_with("Binary files ") || out.len() > (2 << 20) {
            return Ok(GetGitCommitDiffResponse { exists: true, binary: true, diff: String::new() });
        }
        let (norm, _) = normalize_lf(&s);
        Ok(GetGitCommitDiffResponse { exists: true, binary: false, diff: norm })
    }

    fn get_git_working_diff(&self, req: GetGitWorkingDiffRequest) -> Result<GetGitWorkingDiffResponse, ConnectError> {
        let tr = self.get_repo(&req.repo_id)?;
        let repo_path = tr.lock().unwrap().item.path.clone();
        let clean_rel = clean_repo_rel_path(&repo_path, &req.path)
            .map_err(ConnectError::permission_denied)?;

        let has_head = if run_git(&self.git_bin, &repo_path, &["rev-parse", "--verify", "--quiet", "HEAD"]).is_ok() {
            true
        } else {
            run_git(&self.git_bin, &repo_path, &["status", "--porcelain=v1"]).map_err(map_git_err)?;
            false
        };

        if has_head {
            let out = run_git(&self.git_bin, &repo_path, &["diff", "HEAD", "--", &clean_rel])
                .map_err(map_git_err)?;
            if !out.is_empty() {
                let s = String::from_utf8_lossy(&out);
                if s.contains("\nBinary files ") || s.starts_with("Binary files ") || out.len() > (2 << 20) {
                    return Ok(GetGitWorkingDiffResponse { exists: true, binary: true, diff: String::new() });
                }
                let (norm, _) = normalize_lf(&s);
                return Ok(GetGitWorkingDiffResponse { exists: true, binary: false, diff: norm });
            }
        }

        let porcelain = run_git(
            &self.git_bin,
            &repo_path,
            &["status", "--porcelain=v1", "--", &clean_rel],
        )
        .map_err(map_git_err)?;
        let p_str = String::from_utf8_lossy(&porcelain);
        if !p_str.starts_with("?? ") && !(!has_head && p_str.starts_with("A  ")) {
            return Ok(GetGitWorkingDiffResponse { exists: false, ..Default::default() });
        }

        let abs_file = Path::new(&repo_path).join(clean_rel.replace('/', std::path::MAIN_SEPARATOR_STR));
        let lstat = match fs::symlink_metadata(&abs_file) {
            Ok(m) => m,
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
                return Ok(GetGitWorkingDiffResponse { exists: false, ..Default::default() });
            }
            Err(e) => return Err(ConnectError::internal(e.to_string())),
        };
        if lstat.file_type().is_symlink() {
            return Err(ConnectError::permission_denied("git-repos: file path escapes repository root"));
        }
        if lstat.len() > (2 << 20) {
            return Ok(GetGitWorkingDiffResponse { exists: true, binary: true, diff: String::new() });
        }
        if let Ok(real_repo) = fs::canonicalize(&repo_path) {
            let real_file = fs::canonicalize(&abs_file)
                .map_err(|_| ConnectError::permission_denied("git-repos: file path escapes repository root"))?;
            if !real_file.starts_with(&real_repo) {
                return Err(ConnectError::permission_denied("git-repos: file path escapes repository root"));
            }
        }
        let data = fs::read(&abs_file).map_err(|e| ConnectError::internal(e.to_string()))?;
        let probe = data.len().min(8192);
        if data[..probe].contains(&0) {
            return Ok(GetGitWorkingDiffResponse { exists: true, binary: true, diff: String::new() });
        }
        let (norm, line_count) = normalize_lf(&String::from_utf8_lossy(&data));
        let mut diff = format!("--- /dev/null\n+++ b/{clean_rel}\n@@ -0,0 +1,{line_count} @@\n");
        if !norm.is_empty() {
            for ln in norm.strip_suffix('\n').unwrap_or(&norm).split('\n') {
                diff.push('+');
                diff.push_str(ln);
                diff.push('\n');
            }
        }
        Ok(GetGitWorkingDiffResponse { exists: true, binary: false, diff })
    }
}

fn map_git_err(e: GitExecError) -> ConnectError {
    if e.is_missing_revision() {
        ConnectError::not_found(e.msg)
    } else {
        ConnectError::internal(e.msg)
    }
}

fn split_non_empty_lines(raw: &[u8]) -> Vec<String> {
    String::from_utf8_lossy(raw)
        .lines()
        .map(|l| l.trim().to_string())
        .filter(|l| !l.is_empty())
        .collect()
}

fn collect_working_changes(git_bin: &str, repo_path: &str, has_head: bool) -> Result<Vec<GitFileChangeItem>, ConnectError> {
    let st_out = run_git(git_bin, repo_path, &["status", "--porcelain=v1", "-z", "-uall"]).map_err(map_git_err)?;
    if st_out.is_empty() {
        return Ok(Vec::new());
    }
    let mut by_path: HashMap<String, GitFileChangeItem> = HashMap::new();
    let tokens: Vec<&[u8]> = st_out.split(|&b| b == 0).collect();
    let mut i = 0;
    while i < tokens.len() {
        let tok = tokens[i];
        if tok.len() >= 4 {
            let xy = String::from_utf8_lossy(&tok[..2]).to_string();
            let p = String::from_utf8_lossy(&tok[3..]).replace('\\', "/");
            let mut old_p = String::new();
            let kind = if xy == "??" || xy.contains('A') {
                CHANGE_ADDED
            } else if xy.contains('D') {
                CHANGE_DELETED
            } else if xy.contains('R') {
                if i + 1 < tokens.len() {
                    old_p = String::from_utf8_lossy(tokens[i + 1]).replace('\\', "/");
                    i += 1;
                }
                CHANGE_RENAMED
            } else {
                CHANGE_MODIFIED
            };
            let mut item = GitFileChangeItem {
                path: p.clone(),
                status: kind,
                old_path: old_p,
                ..Default::default()
            };
            if xy == "??" {
                let abs = Path::new(repo_path).join(p.replace('/', std::path::MAIN_SEPARATOR_STR));
                if let Ok(data) = fs::read(&abs) {
                    if data.len() <= 256 * 1024 {
                        let probe = data.len().min(8192);
                        if data[..probe].contains(&0) {
                            item.binary = true;
                        } else {
                            let (_, lines) = normalize_lf(&String::from_utf8_lossy(&data));
                            item.additions = lines;
                        }
                    }
                }
            }
            by_path.insert(p, item);
        }
        i += 1;
    }
    if has_head {
        let num_out = run_git(git_bin, repo_path, &["diff", "--numstat", "-z", "HEAD"]).map_err(map_git_err)?;
        apply_numstat_items(&num_out, &mut by_path);
    }
    let mut out: Vec<GitFileChangeItem> = by_path.into_values().collect();
    out.sort_by(|a, b| a.path.cmp(&b.path));
    Ok(out)
}

fn detect_ongoing_operation(git_bin: &str, repo_path: &str, git_dir: &Path) -> Result<Option<GitOperationInfo>, ConnectError> {
    let kind = if fs::symlink_metadata(git_dir.join("rebase-merge")).is_ok()
        || fs::symlink_metadata(git_dir.join("rebase-apply")).is_ok()
    {
        OP_REBASE
    } else if fs::symlink_metadata(git_dir.join("MERGE_HEAD")).is_ok() {
        OP_MERGE
    } else if fs::symlink_metadata(git_dir.join("CHERRY_PICK_HEAD")).is_ok() {
        OP_CHERRY_PICK
    } else if fs::symlink_metadata(git_dir.join("REVERT_HEAD")).is_ok() {
        OP_REVERT
    } else {
        return Ok(None);
    };
    let out = run_git(git_bin, repo_path, &["diff", "--name-only", "--diff-filter=U", "-z"]).map_err(map_git_err)?;
    let conflicts: Vec<String> = out
        .split(|&b| b == 0)
        .filter(|t| !t.is_empty())
        .map(|t| String::from_utf8_lossy(t).replace('\\', "/"))
        .collect();
    Ok(Some(GitOperationInfo { kind, conflicts }))
}

fn main() {
    let env = Arc::new(PluginEnv::from_process(PLUGIN_ID));
    let app = Arc::new(GitReposApp::new(&env));
    if let Err(e) = serve_loopback(env, move |req| app.handle(req)) {
        eprintln!("[git-repos] fatal: {e}");
        std::process::exit(1);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use prost::Message;

    #[test]
    fn parse_remote_and_refs() {
        let r = parse_git_remote_url("origin", "git@github.com:Vantaloom/Vantaloom.git").unwrap();
        assert_eq!(r.host, "GitHub");
        assert_eq!(r.slug, "Vantaloom/Vantaloom");

        let r2 = parse_git_remote_url("origin", "https://git-manager.devin.ai/proxy/github.com/org/repo.git").unwrap();
        assert_eq!(r2.host, "GitHub");
        assert_eq!(r2.slug, "org/repo");

        let refs = parse_decorate_refs("HEAD -> main, origin/main, tag: v1.0.0");
        assert_eq!(refs.len(), 3);
        assert!(refs[0].current && refs[0].kind == REF_BRANCH);
        assert_eq!(refs[1].kind, REF_REMOTE);
        assert_eq!(refs[2].kind, REF_TAG);
    }

    #[test]
    fn safety_checks_and_end_to_end_git() {
        assert!(!is_safe_ref("--exec=foo"));
        assert!(!is_safe_ref("a b"));
        assert!(is_safe_ref("HEAD~1"));
        assert!(clean_repo_rel_path("/tmp/repo", "../etc/passwd").is_err());

        let tmp = std::env::temp_dir().join(format!("vtl-git-test-{}", now_unix_ms()));
        let _ = fs::remove_dir_all(&tmp);
        fs::create_dir_all(&tmp).unwrap();
        let repo_str = tmp.to_string_lossy().to_string();

        run_git("git", &repo_str, &["init"]).unwrap();
        run_git("git", &repo_str, &["config", "user.email", "test@vantaloom.dev"]).unwrap();
        run_git("git", &repo_str, &["config", "user.name", "Vantaloom Bot"]).unwrap();
        fs::write(tmp.join("hello.txt"), "line1\r\nline2\r\n").unwrap();
        run_git("git", &repo_str, &["add", "hello.txt"]).unwrap();
        run_git("git", &repo_str, &["commit", "-m", "init commit"]).unwrap();
        fs::write(tmp.join("untracked.txt"), "a\nb\n").unwrap();

        let data_tmp = std::env::temp_dir().join(format!("vtl-git-data-{}", now_unix_ms()));
        let _ = fs::remove_dir_all(&data_tmp);
        let env = PluginEnv {
            plugin_id: PLUGIN_ID.to_string(),
            node_id: "local".to_string(),
            data_dir: data_tmp.to_string_lossy().to_string(),
            kernel_url: String::new(),
            internal_token: String::new(),
        };
        let app = GitReposApp::new(&env);

        let scan_resp = app
            .scan_git_repos(ScanGitReposRequest {
                folders: vec![GitFolderInput {
                    workspace_root_id: "ws-1".to_string(),
                    name: "demo".to_string(),
                    path: repo_str.clone(),
                }],
                ..Default::default()
            })
            .unwrap();
        assert_eq!(scan_resp.state, SCAN_STATE_READY);
        assert_eq!(scan_resp.repos.len(), 1);
        let repo_id = scan_resp.repos[0].id.clone();

        let st = app.get_git_status(GetGitStatusRequest { repo_id: repo_id.clone(), ..Default::default() }).unwrap();
        assert!(st.exists);
        assert_eq!(st.changes.len(), 1);
        assert_eq!(st.changes[0].path, "untracked.txt");
        assert_eq!(st.changes[0].additions, 2);

        let commits = app.list_git_commits(ListGitCommitsRequest { repo_id: repo_id.clone(), ..Default::default() }).unwrap();
        assert_eq!(commits.commits.len(), 1);
        assert_eq!(commits.commits[0].subject, "init commit");
        assert_eq!(commits.commits[0].author.as_ref().unwrap().kind, AUTHOR_AGENT);

        // Protobuf wire round-trip
        let req_proto = RawRequest {
            path: format!("{SVC_PREFIX}GetGitWorkingDiff"),
            codec: WireCodec::Proto,
            body: GetGitWorkingDiffRequest {
                repo_id: repo_id.clone(),
                path: "untracked.txt".to_string(),
                ..Default::default()
            }
            .encode_to_vec(),
        };
        let resp = app.handle(&req_proto);
        assert_eq!(resp.status, 200);
        let dec = GetGitWorkingDiffResponse::decode(resp.body.as_slice()).unwrap();
        assert!(dec.exists && !dec.binary && dec.diff.contains("+a\n+b\n"));

        let _ = fs::remove_dir_all(&tmp);
    }
}
