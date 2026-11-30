//! WebView2 profiles for Varde windows that run elevated.

#![cfg(windows)]

use std::ffi::OsString;
use std::os::windows::ffi::{OsStrExt, OsStringExt};
use std::path::PathBuf;

use anyhow::{anyhow, bail, Context, Result};

pub enum Profile {
    Setup,
    Relink,
}

impl Profile {
    /// Give each elevated instance a fresh profile. WebView2 launches its
    /// browser as the user signed in to the Windows session. That user's
    /// medium-integrity token needs a direct grant, even if the elevated
    /// app and the browser are running under different accounts.
    pub fn create(self) -> Result<PathBuf> {
        let prefix = match self {
            Self::Setup => "varde-setup-webview-",
            Self::Relink => "varde-relink-webview-",
        };
        let base = windows_dir()?.join("Temp");
        let pid = std::process::id();
        if let Ok(entries) = std::fs::read_dir(&base) {
            for entry in entries.flatten() {
                let name = entry.file_name();
                let Some(rest) = name.to_str().and_then(|name| name.strip_prefix(prefix)) else {
                    continue;
                };
                let owner = rest.split('-').next().and_then(|p| p.parse::<u32>().ok());
                if owner.is_some_and(|owner| owner != pid && !process_alive(owner)) {
                    let _ = std::fs::remove_dir_all(entry.path());
                }
            }
        }

        let user = session_user_sid().context("look up the signed-in user")?;
        let stamp = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        for suffix in 0..=16 {
            let dir = base.join(format!("{prefix}{pid}-{stamp}-{suffix}"));
            // CreateDirectoryW fails if the path already exists. Never adopt
            // a profile owned by another process or pre-created by a user.
            if create_profile_dir(&dir, user.as_deref())
                .with_context(|| format!("create {}", dir.display()))?
            {
                return Ok(dir);
            }
        }
        bail!("could not reserve a WebView2 profile in {}", base.display())
    }
}

/// Returns false if the path was already taken.
fn create_profile_dir(path: &std::path::Path, user: Option<&str>) -> Result<bool> {
    use windows::core::PCWSTR;
    use windows::Win32::Foundation::{LocalFree, ERROR_ALREADY_EXISTS, HLOCAL};
    use windows::Win32::Security::Authorization::{
        ConvertStringSecurityDescriptorToSecurityDescriptorW, SDDL_REVISION_1,
    };
    use windows::Win32::Security::{PSECURITY_DESCRIPTOR, SECURITY_ATTRIBUTES};
    use windows::Win32::Storage::FileSystem::CreateDirectoryW;

    // Apply a protected ACL at creation. Only SYSTEM, Administrators and the
    // session user get access, with grants inherited by WebView2's files.
    let mut sddl = "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)".to_owned();
    if let Some(user) = user {
        sddl.push_str(&format!("(A;OICI;FA;;;{user})"));
    }
    let sddl = w(&sddl);
    let path: Vec<u16> = path.as_os_str().encode_wide().chain(Some(0)).collect();
    let mut descriptor = PSECURITY_DESCRIPTOR::default();
    // SAFETY: both strings are NUL-terminated and the descriptor stays
    // allocated until CreateDirectoryW returns.
    unsafe {
        ConvertStringSecurityDescriptorToSecurityDescriptorW(
            PCWSTR(sddl.as_ptr()),
            SDDL_REVISION_1,
            &mut descriptor,
            None,
        )?;
        let attrs = SECURITY_ATTRIBUTES {
            nLength: std::mem::size_of::<SECURITY_ATTRIBUTES>() as u32,
            lpSecurityDescriptor: descriptor.0,
            ..Default::default()
        };
        let result = CreateDirectoryW(PCWSTR(path.as_ptr()), Some(&attrs));
        let _ = LocalFree(Some(HLOCAL(descriptor.0)));
        match result {
            Ok(()) => Ok(true),
            Err(error) if error.code() == ERROR_ALREADY_EXISTS.to_hresult() => Ok(false),
            Err(error) => Err(error.into()),
        }
    }
}

fn w(s: &str) -> Vec<u16> {
    s.encode_utf16().chain(Some(0)).collect()
}

/// %SystemRoot% from the OS rather than the (inheritable) environment.
fn windows_dir() -> Result<PathBuf> {
    use windows::Win32::System::SystemInformation::GetSystemWindowsDirectoryW;
    let mut buf = [0u16; 260];
    // SAFETY: the buffer is writable and its length is passed implicitly
    let n = unsafe { GetSystemWindowsDirectoryW(Some(&mut buf)) } as usize;
    if n == 0 || n >= buf.len() {
        bail!("GetSystemWindowsDirectory failed");
    }
    Ok(PathBuf::from(OsString::from_wide(&buf[..n])))
}

fn process_alive(pid: u32) -> bool {
    use windows::Win32::Foundation::{CloseHandle, ERROR_INVALID_PARAMETER, STILL_ACTIVE};
    use windows::Win32::System::Threading::{
        GetExitCodeProcess, OpenProcess, PROCESS_QUERY_LIMITED_INFORMATION,
    };
    unsafe {
        // SAFETY: the handle is closed on every path that opened it.
        let h = match OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, false, pid) {
            Ok(handle) => handle,
            // Access denied does not tell us whether another process is alive.
            Err(error) => return error.code() != ERROR_INVALID_PARAMETER.to_hresult(),
        };
        let mut code = 0u32;
        let alive = GetExitCodeProcess(h, &mut code).is_err() || code == STILL_ACTIVE.0 as u32;
        let _ = CloseHandle(h);
        alive
    }
}

/// The SID (as a string) of the user signed in to this process's session —
/// session user name via WTS (no TCB privilege needed, unlike
/// WTSQueryUserToken), resolved to a SID. None when no one is signed in.
fn session_user_sid() -> Result<Option<String>> {
    use windows::core::{PCWSTR, PWSTR};
    use windows::Win32::Security::{LookupAccountNameW, PSID, SID_NAME_USE};
    use windows::Win32::System::RemoteDesktop::{
        ProcessIdToSessionId, WTSDomainName, WTSFreeMemory, WTSQuerySessionInformationW,
        WTSUserName, WTS_CURRENT_SERVER_HANDLE, WTS_INFO_CLASS,
    };

    unsafe fn session_string(session: u32, class: WTS_INFO_CLASS) -> Result<String> {
        let mut p = PWSTR::null();
        let mut bytes = 0u32;
        WTSQuerySessionInformationW(
            Some(WTS_CURRENT_SERVER_HANDLE),
            session,
            class,
            &mut p,
            &mut bytes,
        )
        .map_err(|e| anyhow!("WTSQuerySessionInformation: {e}"))?;
        let s = p.to_string();
        WTSFreeMemory(p.0.cast());
        s.map_err(|e| anyhow!("session string: {e}"))
    }

    unsafe {
        // SAFETY: WTS strings are freed once after copying; the SID buffer
        // outlives every PSID pointing into it.
        let mut session = 0u32;
        ProcessIdToSessionId(std::process::id(), &mut session)
            .map_err(|e| anyhow!("ProcessIdToSessionId: {e}"))?;
        let user = session_string(session, WTSUserName)?;
        if user.is_empty() {
            // no one signed in to this session (e.g. a service context)
            return Ok(None);
        }
        let domain = session_string(session, WTSDomainName)?;
        let account = w(&if domain.is_empty() {
            user
        } else {
            format!("{domain}\\{user}")
        });

        let (mut sid_len, mut dom_len) = (0u32, 0u32);
        let mut kind = SID_NAME_USE::default();
        let _ = LookupAccountNameW(
            PCWSTR::null(),
            PCWSTR(account.as_ptr()),
            None,
            &mut sid_len,
            None,
            &mut dom_len,
            &mut kind,
        );
        if sid_len == 0 {
            bail!("LookupAccountName: no size");
        }
        let mut sid = vec![0u64; (sid_len as usize).div_ceil(8)];
        let mut dom = vec![0u16; dom_len.max(1) as usize];
        LookupAccountNameW(
            PCWSTR::null(),
            PCWSTR(account.as_ptr()),
            Some(PSID(sid.as_mut_ptr().cast())),
            &mut sid_len,
            Some(PWSTR(dom.as_mut_ptr())),
            &mut dom_len,
            &mut kind,
        )
        .map_err(|e| anyhow!("LookupAccountName: {e}"))?;
        sid_string(PSID(sid.as_mut_ptr().cast())).map(Some)
    }
}

/// # Safety
/// `sid` must point to a valid SID.
unsafe fn sid_string(sid: windows::Win32::Security::PSID) -> Result<String> {
    use windows::core::PWSTR;
    use windows::Win32::Foundation::{LocalFree, HLOCAL};
    use windows::Win32::Security::Authorization::ConvertSidToStringSidW;
    let mut s = PWSTR::null();
    ConvertSidToStringSidW(sid, &mut s).map_err(|e| anyhow!("ConvertSidToStringSid: {e}"))?;
    let out = s.to_string();
    let _ = LocalFree(Some(HLOCAL(s.0.cast())));
    out.map_err(|e| anyhow!("SID string: {e}"))
}
