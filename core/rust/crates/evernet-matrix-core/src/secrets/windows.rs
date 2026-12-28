use std::{
    fs::{self, File, OpenOptions},
    io::{self, Read, Write},
    os::windows::{
        ffi::OsStrExt,
        fs::{MetadataExt, OpenOptionsExt},
        io::AsRawHandle,
    },
    path::{Path, PathBuf},
    ptr::{null, null_mut},
};

use sha2::{Digest, Sha256};
use tempfile::NamedTempFile;
use windows_sys::Win32::{
    Foundation::{CloseHandle, LocalFree},
    Security::{
        ACCESS_ALLOWED_ACE, ACL, ACL_REVISION, AddAccessAllowedAceEx,
        Authorization::{GetSecurityInfo, SE_FILE_OBJECT},
        CONTAINER_INHERIT_ACE,
        Cryptography::{
            CRYPT_INTEGER_BLOB, CRYPTPROTECT_UI_FORBIDDEN, CryptProtectData, CryptUnprotectData,
        },
        DACL_SECURITY_INFORMATION, EqualSid, GetAce, GetSecurityDescriptorControl,
        GetTokenInformation, InitializeAcl, InitializeSecurityDescriptor, OBJECT_INHERIT_ACE,
        OWNER_SECURITY_INFORMATION, PSID, SE_DACL_PROTECTED, SECURITY_ATTRIBUTES,
        SECURITY_DESCRIPTOR, SECURITY_MAX_SID_SIZE, SetSecurityDescriptorControl,
        SetSecurityDescriptorDacl, SetSecurityDescriptorOwner, TOKEN_QUERY, TOKEN_USER, TokenUser,
    },
    Storage::FileSystem::{
        CreateDirectoryW, FILE_ALL_ACCESS, FILE_ATTRIBUTE_REPARSE_POINT,
        FILE_FLAG_BACKUP_SEMANTICS, FILE_FLAG_OPEN_REPARSE_POINT, FILE_READ_ATTRIBUTES,
        FILE_SHARE_READ, FILE_SHARE_WRITE, READ_CONTROL,
    },
    System::{
        SystemServices::{ACCESS_ALLOWED_ACE_TYPE, SECURITY_DESCRIPTOR_REVISION},
        Threading::{GetCurrentProcess, OpenProcessToken},
    },
};
use zeroize::{Zeroize, Zeroizing};

use super::{SecretError, SecretStore};
use crate::profile::Profile;

pub(crate) struct WindowsDpapiStore {
    directory: Option<PathBuf>,
}

impl WindowsDpapiStore {
    pub(crate) fn from_env() -> Self {
        // A missing profile root is a storage error at use time. DPAPI is
        // still the available backend when the user fixes the configuration.
        Self::new(Profile::data_root().ok().as_deref())
    }

    pub(super) fn new(root: Option<&Path>) -> Self {
        Self {
            directory: root.map(|path| path.join("secrets")),
        }
    }

    fn directory(&self) -> Result<&Path, SecretError> {
        self.directory.as_deref().ok_or(SecretError::WindowsStorage)
    }

    fn entry(directory: &Path, account: &str) -> PathBuf {
        // Profile supplies the full profile:<id>:<slot> account. Keep even arbitrary
        // probe names out of the Windows path namespace.
        let digest = Sha256::digest(account.as_bytes());
        let name: String = digest.iter().map(|byte| format!("{byte:02x}")).collect();
        directory.join(name).with_extension("dpapi")
    }

    // Keep a non-delete-sharing handle open through each operation. Reads and
    // availability probes never create a directory or change its permissions.
    fn open_directory(path: &Path, create: bool) -> Result<File, SecretError> {
        let mut user = TokenUserBuffer {
            user: TOKEN_USER::default(),
            sid: [0; SECURITY_MAX_SID_SIZE as usize],
        };
        let sid = user.current_sid()?;
        if create {
            create_private_directory(path, sid)?;
        }
        let directory = OpenOptions::new()
            .access_mode(READ_CONTROL | FILE_READ_ATTRIBUTES)
            .share_mode(FILE_SHARE_READ | FILE_SHARE_WRITE)
            .custom_flags(FILE_FLAG_BACKUP_SEMANTICS | FILE_FLAG_OPEN_REPARSE_POINT)
            .open(path)
            .map_err(storage_error)?;
        let metadata = directory.metadata().map_err(storage_error)?;
        if !metadata.is_dir()
            || metadata.file_attributes() & FILE_ATTRIBUTE_REPARSE_POINT != 0
            || !private_acl(&directory, sid)
        {
            return Err(SecretError::WindowsStorage);
        }
        Ok(directory)
    }
}

fn storage_error(_: io::Error) -> SecretError {
    // Filesystem access denial does not indicate a locked credential store.
    SecretError::WindowsStorage
}

impl SecretStore for WindowsDpapiStore {
    fn capability_name(&self) -> &'static str {
        "windows-dpapi"
    }

    fn get_secret(&self, account: &str) -> Result<Option<Zeroizing<Vec<u8>>>, SecretError> {
        let directory = self.directory()?;
        if !directory.try_exists().map_err(storage_error)? {
            return Ok(None);
        }
        let _directory = Self::open_directory(directory, false)?;
        let mut input = match OpenOptions::new()
            .read(true)
            .custom_flags(FILE_FLAG_OPEN_REPARSE_POINT)
            .open(Self::entry(directory, account))
        {
            Ok(file) => file,
            Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(None),
            Err(e) => return Err(storage_error(e)),
        };
        let mut bytes = Vec::new();
        input.read_to_end(&mut bytes).map_err(storage_error)?;
        dpapi(account, &bytes, Operation::Unprotect).map(Some)
    }

    fn set_secret(&self, account: &str, value: &Zeroizing<Vec<u8>>) -> Result<(), SecretError> {
        let directory = self.directory()?;
        let encrypted = dpapi(account, value, Operation::Protect)?;
        let _directory = Self::open_directory(directory, true)?;
        let mut pending = NamedTempFile::new_in(directory).map_err(storage_error)?;
        pending.write_all(&encrypted).map_err(storage_error)?;
        pending.as_file().sync_all().map_err(storage_error)?;
        pending
            .persist(Self::entry(directory, account))
            .map_err(|e| storage_error(e.error))?;
        Ok(())
    }

    fn delete_secret(&self, account: &str) -> Result<(), SecretError> {
        let directory = self.directory()?;
        if !directory.try_exists().map_err(storage_error)? {
            return Ok(());
        }
        let _directory = Self::open_directory(directory, false)?;
        match fs::remove_file(Self::entry(directory, account)) {
            Ok(()) => Ok(()),
            Err(e) if e.kind() == io::ErrorKind::NotFound => Ok(()),
            Err(e) => Err(storage_error(e)),
        }
    }
}

enum Operation {
    Protect,
    Unprotect,
}

fn blob(bytes: &[u8]) -> Result<CRYPT_INTEGER_BLOB, SecretError> {
    Ok(CRYPT_INTEGER_BLOB {
        cbData: bytes
            .len()
            .try_into()
            .map_err(|_| SecretError::WindowsStorage)?,
        pbData: bytes.as_ptr().cast_mut(),
    })
}

fn dpapi(
    account: &str,
    data: &[u8],
    operation: Operation,
) -> Result<Zeroizing<Vec<u8>>, SecretError> {
    let input = blob(data)?;
    let entropy = blob(account.as_bytes())?;
    let mut output = CRYPT_INTEGER_BLOB::default();
    // Both calls borrow their inputs and return a LocalAlloc buffer. Omit
    // LOCAL_MACHINE to bind the ciphertext to the current Windows user.
    unsafe {
        let ok = match operation {
            Operation::Protect => CryptProtectData(
                &input,
                null(),
                &entropy,
                null(),
                null(),
                CRYPTPROTECT_UI_FORBIDDEN,
                &mut output,
            ),
            Operation::Unprotect => CryptUnprotectData(
                &input,
                null_mut(),
                &entropy,
                null(),
                null(),
                CRYPTPROTECT_UI_FORBIDDEN,
                &mut output,
            ),
        };
        if ok == 0 {
            return Err(storage_error(io::Error::last_os_error()));
        }
        if output.pbData.is_null() {
            return Err(SecretError::WindowsStorage);
        }
        let bytes = std::slice::from_raw_parts_mut(output.pbData, output.cbData as usize);
        let result = Zeroizing::new(bytes.to_vec());
        bytes.zeroize();
        LocalFree(output.pbData.cast());
        Ok(result)
    }
}

// GetTokenInformation places the SID after TOKEN_USER in the same allocation.
#[repr(C)]
struct TokenUserBuffer {
    user: TOKEN_USER,
    sid: [u8; SECURITY_MAX_SID_SIZE as usize],
}

impl TokenUserBuffer {
    fn current_sid(&mut self) -> Result<PSID, SecretError> {
        let mut token = null_mut();
        let mut written = 0;
        // The caller retains this buffer in place while using the returned SID.
        unsafe {
            if OpenProcessToken(GetCurrentProcess(), TOKEN_QUERY, &mut token) == 0 {
                return Err(SecretError::UnsupportedPlatform);
            }
            let ok = GetTokenInformation(
                token,
                TokenUser,
                std::ptr::from_mut(self).cast(),
                size_of::<Self>() as u32,
                &mut written,
            );
            CloseHandle(token);
            if ok == 0 {
                return Err(SecretError::UnsupportedPlatform);
            }
            Ok(self.user.User.Sid)
        }
    }
}

const INHERIT: u32 = OBJECT_INHERIT_ACE | CONTAINER_INHERIT_ACE;

fn create_private_directory(path: &Path, sid: PSID) -> Result<(), SecretError> {
    let path: Vec<_> = path.as_os_str().encode_wide().chain([0]).collect();
    let mut descriptor = SECURITY_DESCRIPTOR::default();
    let sd = std::ptr::from_mut(&mut descriptor).cast();
    const ACL_BYTES: usize =
        size_of::<ACL>() + size_of::<ACCESS_ALLOWED_ACE>() + SECURITY_MAX_SID_SIZE as usize;
    let mut buffer = [0u32; ACL_BYTES.div_ceil(4)];
    let acl = buffer.as_mut_ptr().cast();
    // Install a protected DACL at creation. The absolute descriptor borrows
    // the aligned ACL and token SID only until CreateDirectoryW returns.
    unsafe {
        if InitializeAcl(acl, ACL_BYTES as u32, ACL_REVISION) == 0
            || AddAccessAllowedAceEx(acl, ACL_REVISION, INHERIT, FILE_ALL_ACCESS, sid) == 0
            || InitializeSecurityDescriptor(sd, SECURITY_DESCRIPTOR_REVISION) == 0
            || SetSecurityDescriptorOwner(sd, sid, 0) == 0
            || SetSecurityDescriptorDacl(sd, 1, acl, 0) == 0
            || SetSecurityDescriptorControl(sd, SE_DACL_PROTECTED, SE_DACL_PROTECTED) == 0
        {
            return Err(SecretError::WindowsStorage);
        }
        let attributes = SECURITY_ATTRIBUTES {
            nLength: size_of::<SECURITY_ATTRIBUTES>() as u32,
            lpSecurityDescriptor: sd,
            bInheritHandle: 0,
        };
        if CreateDirectoryW(path.as_ptr(), &attributes) == 0 {
            let err = io::Error::last_os_error();
            if err.kind() != io::ErrorKind::AlreadyExists {
                return Err(storage_error(err));
            }
        }
    }
    Ok(())
}

fn private_acl(directory: &File, sid: PSID) -> bool {
    let mut owner = null_mut();
    let mut acl = null_mut();
    let mut descriptor = null_mut();
    let mut control = 0;
    let mut revision = 0;
    let mut ace = null_mut();
    // GetSecurityInfo owns all returned pointers in one LocalAlloc descriptor.
    // Accept only the single, inheritable current-user allow entry we create.
    unsafe {
        if GetSecurityInfo(
            directory.as_raw_handle(),
            SE_FILE_OBJECT,
            OWNER_SECURITY_INFORMATION | DACL_SECURITY_INFORMATION,
            &mut owner,
            null_mut(),
            &mut acl,
            null_mut(),
            &mut descriptor,
        ) != 0
        {
            return false;
        }
        let valid = !owner.is_null()
            && EqualSid(owner, sid) != 0
            && GetSecurityDescriptorControl(descriptor, &mut control, &mut revision) != 0
            && control & SE_DACL_PROTECTED != 0
            && !acl.is_null()
            && (*acl).AceCount == 1
            && GetAce(acl, 0, &mut ace) != 0
            && {
                let allow = ace.cast::<ACCESS_ALLOWED_ACE>();
                u32::from((*allow).Header.AceType) == ACCESS_ALLOWED_ACE_TYPE
                    && u32::from((*allow).Header.AceFlags) == INHERIT
                    && (*allow).Mask == FILE_ALL_ACCESS
                    && EqualSid((&raw mut (*allow).SidStart).cast(), sid) != 0
            };
        LocalFree(descriptor);
        valid
    }
}
