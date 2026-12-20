//! Keep the Windows config and worker cache private to this user and SYSTEM.
use anyhow::{Context, Result, ensure};
use std::{
    fs::OpenOptions,
    io,
    os::windows::{
        fs::{MetadataExt, OpenOptionsExt},
        io::{AsRawHandle, FromRawHandle, OwnedHandle},
    },
    path::Path,
    ptr::{null, null_mut},
};
use windows_sys::Win32::{
    Foundation::{ERROR_SUCCESS, GENERIC_ALL, LocalFree},
    Security::{
        Authorization::{
            EXPLICIT_ACCESS_W, GRANT_ACCESS, SE_FILE_OBJECT, SetEntriesInAclW, SetSecurityInfo,
            TRUSTEE_IS_SID, TRUSTEE_IS_USER, TRUSTEE_IS_WELL_KNOWN_GROUP, TRUSTEE_W,
        },
        CreateWellKnownSid, DACL_SECURITY_INFORMATION, GetTokenInformation, NO_INHERITANCE,
        PROTECTED_DACL_SECURITY_INFORMATION, PSID, SECURITY_MAX_SID_SIZE,
        SUB_CONTAINERS_AND_OBJECTS_INHERIT, TOKEN_QUERY, TOKEN_USER, TokenUser, WinLocalSystemSid,
    },
    Storage::FileSystem::{
        FILE_ATTRIBUTE_REPARSE_POINT, FILE_FLAG_BACKUP_SEMANTICS, FILE_FLAG_OPEN_REPARSE_POINT,
        FILE_READ_ATTRIBUTES, READ_CONTROL, WRITE_DAC,
    },
    System::Threading::{GetCurrentProcess, OpenProcessToken},
};

// Windows writes the SID into the caller's buffer following TOKEN_USER.
// SID sub-authorities require DWORD alignment.
type SidBuffer = [u32; (SECURITY_MAX_SID_SIZE as usize).div_ceil(size_of::<u32>())];

#[repr(C)]
#[derive(Default)]
struct TokenBuffer {
    header: TOKEN_USER,
    sid: SidBuffer,
}

pub fn restrict(path: &Path) -> Result<()> {
    // Inspect and modify the same open object. Never traverse the final
    // component if it is a symlink, junction, or other reparse point.
    let file = OpenOptions::new()
        .access_mode(FILE_READ_ATTRIBUTES | READ_CONTROL | WRITE_DAC)
        .custom_flags(FILE_FLAG_BACKUP_SEMANTICS | FILE_FLAG_OPEN_REPARSE_POINT)
        .open(path)
        .with_context(|| format!("open {} for permission changes", path.display()))?;
    let metadata = file.metadata()?;
    ensure!(
        metadata.file_attributes() & FILE_ATTRIBUTE_REPARSE_POINT == 0,
        "refusing to change permissions on reparse point {}",
        path.display()
    );

    let mut raw = null_mut();
    // SAFETY: raw is a writable HANDLE slot. On success ownership passes
    // to OwnedHandle, which closes the token on all return paths.
    let token = unsafe {
        if OpenProcessToken(GetCurrentProcess(), TOKEN_QUERY, &mut raw) == 0 {
            return Err(io::Error::last_os_error()).context("open process token");
        }
        OwnedHandle::from_raw_handle(raw)
    };
    let mut user = TokenBuffer::default();
    let mut system = SidBuffer::default();
    let mut returned = 0;
    let mut size = SECURITY_MAX_SID_SIZE;
    // SAFETY: Both buffers are correctly aligned and remain in place until
    // SetEntriesInAclW copies their SIDs. Sizes are byte counts.
    unsafe {
        if GetTokenInformation(
            token.as_raw_handle(),
            TokenUser,
            (&raw mut user).cast(),
            size_of::<TokenBuffer>() as u32,
            &mut returned,
        ) == 0
        {
            return Err(io::Error::last_os_error()).context("resolve current Windows user SID");
        }
        if CreateWellKnownSid(
            WinLocalSystemSid,
            null_mut(),
            system.as_mut_ptr().cast(),
            &mut size,
        ) == 0
        {
            return Err(io::Error::last_os_error()).context("resolve Windows SYSTEM SID");
        }
    }

    let entry = |sid: PSID, kind| EXPLICIT_ACCESS_W {
        grfAccessPermissions: GENERIC_ALL,
        grfAccessMode: GRANT_ACCESS,
        grfInheritance: if metadata.is_dir() {
            SUB_CONTAINERS_AND_OBJECTS_INHERIT
        } else {
            NO_INHERITANCE
        },
        Trustee: TRUSTEE_W {
            TrusteeForm: TRUSTEE_IS_SID,
            TrusteeType: kind,
            ptstrName: sid.cast(),
            ..Default::default()
        },
    };
    let entries = [
        entry(user.header.User.Sid, TRUSTEE_IS_USER),
        entry(system.as_mut_ptr().cast(), TRUSTEE_IS_WELL_KNOWN_GROUP),
    ];
    let mut acl = null_mut();
    // SAFETY: Each trustee references a live SID, and a null old ACL asks
    // Windows for a fresh, LocalAlloc-owned ACL with just these entries.
    let status =
        unsafe { SetEntriesInAclW(entries.len() as u32, entries.as_ptr(), null(), &mut acl) };
    if status != ERROR_SUCCESS {
        return Err(io::Error::from_raw_os_error(status as i32))
            .context("build private Windows ACL");
    }
    ensure!(!acl.is_null(), "Windows returned an empty ACL pointer");

    // SAFETY: file and acl remain valid for the synchronous call. Free the
    // ACL on success and failure before interpreting the returned status.
    let status = unsafe {
        let result = SetSecurityInfo(
            file.as_raw_handle(),
            SE_FILE_OBJECT,
            DACL_SECURITY_INFORMATION | PROTECTED_DACL_SECURITY_INFORMATION,
            null_mut(),
            null_mut(),
            acl,
            null(),
        );
        LocalFree(acl.cast());
        result
    };
    if status != ERROR_SUCCESS {
        return Err(io::Error::from_raw_os_error(status as i32))
            .with_context(|| format!("set private Windows ACL on {}", path.display()));
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use windows_sys::Win32::Security::{
        Authorization::GetSecurityInfo, GetSecurityDescriptorControl, SE_DACL_PROTECTED,
    };

    fn assert_private(path: &Path) {
        let file = OpenOptions::new()
            .access_mode(READ_CONTROL)
            .custom_flags(FILE_FLAG_BACKUP_SEMANTICS)
            .open(path)
            .unwrap();
        let mut sd = null_mut();
        let mut acl = null_mut();
        let mut control = 0;
        let mut revision = 0;
        // SAFETY: The returned DACL is part of the descriptor allocation.
        // Read its header before releasing the descriptor with LocalFree.
        let (valid, count) = unsafe {
            let status = GetSecurityInfo(
                file.as_raw_handle(),
                SE_FILE_OBJECT,
                DACL_SECURITY_INFORMATION,
                null_mut(),
                null_mut(),
                &mut acl,
                null_mut(),
                &mut sd,
            );
            assert_eq!(status, ERROR_SUCCESS);
            let count = acl.as_ref().map(|a| a.AceCount);
            let valid = GetSecurityDescriptorControl(sd, &mut control, &mut revision);
            LocalFree(sd);
            (valid, count)
        };
        assert_ne!(valid, 0);
        assert_ne!(control & SE_DACL_PROTECTED, 0);
        assert_eq!(count, Some(2));
    }

    #[test]
    fn can_reopen_and_restrict_a_private_directory_and_child() {
        let dir = tempfile::tempdir().unwrap();
        restrict(dir.path()).unwrap();
        let child = dir.path().join("example");
        std::fs::write(&child, b"saved").unwrap();
        restrict(&child).unwrap();
        restrict(dir.path()).unwrap();
        assert_private(dir.path());
        assert_private(&child);
        assert_eq!(std::fs::read(&child).unwrap(), b"saved");
    }
}
