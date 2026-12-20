use prost::Message;
use serde::{Deserialize, Deserializer, Serialize, Serializer};

fn is_zero_i32(v: &i32) -> bool { *v == 0 }
fn is_zero_u32(v: &u32) -> bool { *v == 0 }
fn is_zero_i64(v: &i64) -> bool { *v == 0 }
fn is_zero_u64(v: &u64) -> bool { *v == 0 }
fn is_false(v: &bool) -> bool { !*v }

mod serde_i64 {
    use super::*;
    pub fn serialize<S: Serializer>(v: &i64, s: S) -> Result<S::Ok, S::Error> {
        s.serialize_str(&v.to_string())
    }
    pub fn deserialize<'de, D: Deserializer<'de>>(d: D) -> Result<i64, D::Error> {
        #[derive(Deserialize)]
        #[serde(untagged)]
        enum V { I(i64), S(String) }
        match Option::<V>::deserialize(d)? {
            None => Ok(0),
            Some(V::I(i)) => Ok(i),
            Some(V::S(s)) => Ok(s.parse().unwrap_or(0)),
        }
    }
}

mod serde_u64 {
    use super::*;
    pub fn serialize<S: Serializer>(v: &u64, s: S) -> Result<S::Ok, S::Error> {
        s.serialize_str(&v.to_string())
    }
    pub fn deserialize<'de, D: Deserializer<'de>>(d: D) -> Result<u64, D::Error> {
        #[derive(Deserialize)]
        #[serde(untagged)]
        enum V { U(u64), S(String) }
        match Option::<V>::deserialize(d)? {
            None => Ok(0),
            Some(V::U(u)) => Ok(u),
            Some(V::S(s)) => Ok(s.parse().unwrap_or(0)),
        }
    }
}

macro_rules! proto_enum_serde {
    ($mod_name:ident, $($val:expr => $name:expr),+ $(,)?) => {
        mod $mod_name {
            use super::*;
            pub fn serialize<S: Serializer>(v: &i32, s: S) -> Result<S::Ok, S::Error> {
                match *v {
                    $($val => s.serialize_str($name),)+
                    other => s.serialize_i32(other),
                }
            }
            pub fn deserialize<'de, D: Deserializer<'de>>(d: D) -> Result<i32, D::Error> {
                #[derive(Deserialize)]
                #[serde(untagged)]
                enum V { I(i32), S(String) }
                match Option::<V>::deserialize(d)? {
                    None => Ok(0),
                    Some(V::I(i)) => Ok(i),
                    Some(V::S(st)) => match st.as_str() {
                        $($name => Ok($val),)+
                        _ => Ok(st.parse().unwrap_or(0)),
                    },
                }
            }
        }
    };
}

pub const SCAN_STATE_READY: i32 = 1;
pub const SCAN_STATE_NO_GIT: i32 = 2;

pub const AUTHOR_HUMAN: i32 = 1;
pub const AUTHOR_AGENT: i32 = 2;

pub const REF_BRANCH: i32 = 1;
pub const REF_REMOTE: i32 = 2;
pub const REF_TAG: i32 = 3;

pub const CHANGE_ADDED: i32 = 1;
pub const CHANGE_MODIFIED: i32 = 2;
pub const CHANGE_DELETED: i32 = 3;
pub const CHANGE_RENAMED: i32 = 4;

pub const OP_MERGE: i32 = 1;
pub const OP_REBASE: i32 = 2;
pub const OP_CHERRY_PICK: i32 = 3;
pub const OP_REVERT: i32 = 4;

proto_enum_serde!(
    serde_scan_state,
    0 => "GIT_SCAN_STATE_UNSPECIFIED",
    1 => "GIT_SCAN_STATE_READY",
    2 => "GIT_SCAN_STATE_NO_GIT",
    3 => "GIT_SCAN_STATE_FAILED",
);

proto_enum_serde!(
    serde_author_kind,
    0 => "GIT_AUTHOR_KIND_UNSPECIFIED",
    1 => "GIT_AUTHOR_KIND_HUMAN",
    2 => "GIT_AUTHOR_KIND_AGENT",
);

proto_enum_serde!(
    serde_ref_kind,
    0 => "GIT_REF_KIND_UNSPECIFIED",
    1 => "GIT_REF_KIND_BRANCH",
    2 => "GIT_REF_KIND_REMOTE",
    3 => "GIT_REF_KIND_TAG",
);

proto_enum_serde!(
    serde_change_kind,
    0 => "GIT_CHANGE_KIND_UNSPECIFIED",
    1 => "GIT_CHANGE_KIND_ADDED",
    2 => "GIT_CHANGE_KIND_MODIFIED",
    3 => "GIT_CHANGE_KIND_DELETED",
    4 => "GIT_CHANGE_KIND_RENAMED",
);

proto_enum_serde!(
    serde_op_kind,
    0 => "GIT_OPERATION_KIND_UNSPECIFIED",
    1 => "GIT_OPERATION_KIND_MERGE",
    2 => "GIT_OPERATION_KIND_REBASE",
    3 => "GIT_OPERATION_KIND_CHERRY_PICK",
    4 => "GIT_OPERATION_KIND_REVERT",
);

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct NodeTarget {
    #[prost(string, tag = "1")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub node_id: String,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct PageRequest {
    #[prost(string, tag = "1")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub cursor: String,
    #[prost(uint32, tag = "2")]
    #[serde(skip_serializing_if = "is_zero_u32")]
    pub limit: u32,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct PageMeta {
    #[prost(string, tag = "1")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub next_cursor: String,
    #[prost(string, tag = "2")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub prev_cursor: String,
    #[prost(bool, tag = "3")]
    #[serde(skip_serializing_if = "is_false")]
    pub has_more: bool,
    #[prost(bool, tag = "4")]
    #[serde(skip_serializing_if = "is_false")]
    pub has_earlier: bool,
    #[prost(uint64, tag = "5")]
    #[serde(skip_serializing_if = "is_zero_u64", with = "serde_u64")]
    pub total_count: u64,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GitFolderInput {
    #[prost(string, tag = "1")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub workspace_root_id: String,
    #[prost(string, tag = "2")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[prost(string, tag = "3")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub path: String,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GitRemoteInfo {
    #[prost(string, tag = "1")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[prost(string, tag = "2")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub host: String,
    #[prost(string, tag = "3")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub slug: String,
    #[prost(string, tag = "4")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub url: String,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GitRepoItem {
    #[prost(string, tag = "1")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub id: String,
    #[prost(string, tag = "2")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[prost(string, tag = "3")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub path: String,
    #[prost(string, tag = "4")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub folder: String,
    #[prost(string, tag = "5")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub relative: String,
    #[prost(message, optional, tag = "6")]
    #[serde(skip_serializing_if = "Option::is_none")]
    pub remote: Option<GitRemoteInfo>,
    #[prost(string, tag = "7")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub workspace_root: String,
    #[prost(string, tag = "8")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub node_id: String,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GitPersonInfo {
    #[prost(string, tag = "1")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[prost(string, tag = "2")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub email: String,
    #[prost(int32, tag = "3")]
    #[serde(skip_serializing_if = "is_zero_i32", with = "serde_author_kind")]
    pub kind: i32,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GitRefItem {
    #[prost(int32, tag = "1")]
    #[serde(skip_serializing_if = "is_zero_i32", with = "serde_ref_kind")]
    pub kind: i32,
    #[prost(string, tag = "2")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[prost(bool, tag = "3")]
    #[serde(skip_serializing_if = "is_false")]
    pub current: bool,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GitFileChangeItem {
    #[prost(string, tag = "1")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub path: String,
    #[prost(int32, tag = "2")]
    #[serde(skip_serializing_if = "is_zero_i32", with = "serde_change_kind")]
    pub status: i32,
    #[prost(uint32, tag = "3")]
    #[serde(skip_serializing_if = "is_zero_u32")]
    pub additions: u32,
    #[prost(uint32, tag = "4")]
    #[serde(skip_serializing_if = "is_zero_u32")]
    pub deletions: u32,
    #[prost(string, tag = "5")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub old_path: String,
    #[prost(bool, tag = "6")]
    #[serde(skip_serializing_if = "is_false")]
    pub binary: bool,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GitOperationInfo {
    #[prost(int32, tag = "1")]
    #[serde(skip_serializing_if = "is_zero_i32", with = "serde_op_kind")]
    pub kind: i32,
    #[prost(string, repeated, tag = "2")]
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub conflicts: Vec<String>,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GitCommitItem {
    #[prost(string, tag = "1")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub hash: String,
    #[prost(string, tag = "2")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub short_hash: String,
    #[prost(string, repeated, tag = "3")]
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub parents: Vec<String>,
    #[prost(message, optional, tag = "4")]
    #[serde(skip_serializing_if = "Option::is_none")]
    pub author: Option<GitPersonInfo>,
    #[prost(int64, tag = "5")]
    #[serde(skip_serializing_if = "is_zero_i64", with = "serde_i64")]
    pub at_unix_ms: i64,
    #[prost(string, tag = "6")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub subject: String,
    #[prost(string, tag = "7")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub body: String,
    #[prost(message, repeated, tag = "8")]
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub refs: Vec<GitRefItem>,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GitBranchItem {
    #[prost(string, tag = "1")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[prost(bool, tag = "2")]
    #[serde(skip_serializing_if = "is_false")]
    pub current: bool,
    #[prost(string, tag = "3")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub upstream: String,
    #[prost(uint32, tag = "4")]
    #[serde(skip_serializing_if = "is_zero_u32")]
    pub ahead: u32,
    #[prost(uint32, tag = "5")]
    #[serde(skip_serializing_if = "is_zero_u32")]
    pub behind: u32,
    #[prost(string, tag = "6")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub tip: String,
    #[prost(int64, tag = "7")]
    #[serde(skip_serializing_if = "is_zero_i64", with = "serde_i64")]
    pub at_unix_ms: i64,
    #[prost(bool, tag = "8")]
    #[serde(skip_serializing_if = "is_false")]
    pub remote_only: bool,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct ScanGitReposRequest {
    #[prost(message, optional, tag = "1")]
    #[serde(skip_serializing_if = "Option::is_none")]
    pub target: Option<NodeTarget>,
    #[prost(string, tag = "2")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub conversation_id: String,
    #[prost(message, repeated, tag = "3")]
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub folders: Vec<GitFolderInput>,
    #[prost(bool, tag = "4")]
    #[serde(skip_serializing_if = "is_false")]
    pub force_rescan: bool,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct ScanGitReposResponse {
    #[prost(int32, tag = "1")]
    #[serde(skip_serializing_if = "is_zero_i32", with = "serde_scan_state")]
    pub state: i32,
    #[prost(message, repeated, tag = "2")]
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub repos: Vec<GitRepoItem>,
    #[prost(string, repeated, tag = "3")]
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub plain_folders: Vec<String>,
    #[prost(int64, tag = "4")]
    #[serde(skip_serializing_if = "is_zero_i64", with = "serde_i64")]
    pub scanned_at_unix_ms: i64,
    #[prost(string, tag = "5")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub error_message: String,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GetGitStatusRequest {
    #[prost(message, optional, tag = "1")]
    #[serde(skip_serializing_if = "Option::is_none")]
    pub target: Option<NodeTarget>,
    #[prost(string, tag = "2")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub repo_id: String,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GetGitStatusResponse {
    #[prost(bool, tag = "1")]
    #[serde(skip_serializing_if = "is_false")]
    pub exists: bool,
    #[prost(string, tag = "2")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub branch: String,
    #[prost(string, tag = "3")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub head: String,
    #[prost(string, tag = "4")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub head_tag: String,
    #[prost(string, tag = "5")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub upstream: String,
    #[prost(uint32, tag = "6")]
    #[serde(skip_serializing_if = "is_zero_u32")]
    pub ahead: u32,
    #[prost(uint32, tag = "7")]
    #[serde(skip_serializing_if = "is_zero_u32")]
    pub behind: u32,
    #[prost(string, repeated, tag = "8")]
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub unpushed: Vec<String>,
    #[prost(string, repeated, tag = "9")]
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub incoming: Vec<String>,
    #[prost(string, tag = "10")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub default_branch: String,
    #[prost(string, tag = "11")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub base: String,
    #[prost(message, repeated, tag = "12")]
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub changes: Vec<GitFileChangeItem>,
    #[prost(message, optional, tag = "13")]
    #[serde(skip_serializing_if = "Option::is_none")]
    pub operation: Option<GitOperationInfo>,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct ListGitCommitsRequest {
    #[prost(message, optional, tag = "1")]
    #[serde(skip_serializing_if = "Option::is_none")]
    pub target: Option<NodeTarget>,
    #[prost(string, tag = "2")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub repo_id: String,
    #[prost(message, optional, tag = "3")]
    #[serde(skip_serializing_if = "Option::is_none")]
    pub page: Option<PageRequest>,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct ListGitCommitsResponse {
    #[prost(message, optional, tag = "1")]
    #[serde(skip_serializing_if = "Option::is_none")]
    pub page_meta: Option<PageMeta>,
    #[prost(message, repeated, tag = "2")]
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub commits: Vec<GitCommitItem>,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct ListGitBranchesRequest {
    #[prost(message, optional, tag = "1")]
    #[serde(skip_serializing_if = "Option::is_none")]
    pub target: Option<NodeTarget>,
    #[prost(string, tag = "2")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub repo_id: String,
    #[prost(message, optional, tag = "3")]
    #[serde(skip_serializing_if = "Option::is_none")]
    pub page: Option<PageRequest>,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct ListGitBranchesResponse {
    #[prost(message, optional, tag = "1")]
    #[serde(skip_serializing_if = "Option::is_none")]
    pub page_meta: Option<PageMeta>,
    #[prost(message, repeated, tag = "2")]
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub branches: Vec<GitBranchItem>,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GetGitCommitRequest {
    #[prost(message, optional, tag = "1")]
    #[serde(skip_serializing_if = "Option::is_none")]
    pub target: Option<NodeTarget>,
    #[prost(string, tag = "2")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub repo_id: String,
    #[prost(string, tag = "3")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub hash: String,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GetGitCommitResponse {
    #[prost(bool, tag = "1")]
    #[serde(skip_serializing_if = "is_false")]
    pub exists: bool,
    #[prost(message, optional, tag = "2")]
    #[serde(skip_serializing_if = "Option::is_none")]
    pub commit: Option<GitCommitItem>,
    #[prost(message, repeated, tag = "3")]
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub files: Vec<GitFileChangeItem>,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GetGitCommitDiffRequest {
    #[prost(message, optional, tag = "1")]
    #[serde(skip_serializing_if = "Option::is_none")]
    pub target: Option<NodeTarget>,
    #[prost(string, tag = "2")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub repo_id: String,
    #[prost(string, tag = "3")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub hash: String,
    #[prost(string, tag = "4")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub path: String,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GetGitCommitDiffResponse {
    #[prost(bool, tag = "1")]
    #[serde(skip_serializing_if = "is_false")]
    pub exists: bool,
    #[prost(bool, tag = "2")]
    #[serde(skip_serializing_if = "is_false")]
    pub binary: bool,
    #[prost(string, tag = "3")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub diff: String,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GetGitWorkingDiffRequest {
    #[prost(message, optional, tag = "1")]
    #[serde(skip_serializing_if = "Option::is_none")]
    pub target: Option<NodeTarget>,
    #[prost(string, tag = "2")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub repo_id: String,
    #[prost(string, tag = "3")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub path: String,
}

#[derive(Clone, PartialEq, Message, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct GetGitWorkingDiffResponse {
    #[prost(bool, tag = "1")]
    #[serde(skip_serializing_if = "is_false")]
    pub exists: bool,
    #[prost(bool, tag = "2")]
    #[serde(skip_serializing_if = "is_false")]
    pub binary: bool,
    #[prost(string, tag = "3")]
    #[serde(skip_serializing_if = "String::is_empty")]
    pub diff: String,
}
