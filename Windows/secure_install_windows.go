package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const secureInstallKey = `SOFTWARE\Sharkode\SecureDesktop`

func sameSecurePath(path, other string) bool {
	return path != "" && other != "" && strings.EqualFold(filepath.Clean(path), filepath.Clean(other))
}

func sameSecureHash(sum, expected string) bool {
	return len(sum) == 64 && len(expected) == 64 && subtle.ConstantTimeCompare([]byte(sum), []byte(strings.ToLower(expected))) == 1
}

func secureFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

type secureImage struct{ path, sum string }

var currentSecureImage = sync.OnceValues(func() (secureImage, error) {
	exe, err := secureExecutable()
	if err != nil {
		return secureImage{}, err
	}
	sum, err := secureFileSHA256(exe)
	return secureImage{exe, sum}, err
})

func secureInstallInfo() (clientHash, servicePath string) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, secureInstallKey, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return "", ""
	}
	defer key.Close()
	if value, kind, err := key.GetStringValue("ClientSHA256"); err == nil && kind == registry.SZ {
		clientHash = value
	}
	if value, kind, err := key.GetStringValue("ServicePath"); err == nil && kind == registry.SZ {
		servicePath = value
	}
	return clientHash, servicePath
}

func writeSecureInstallInfo(clientHash, servicePath string) error {
	key, _, err := registry.CreateKey(registry.LOCAL_MACHINE, secureInstallKey, registry.SET_VALUE|registry.WOW64_64KEY|windows.WRITE_DAC|windows.WRITE_OWNER)
	if err != nil {
		return err
	}
	defer key.Close()
	sd, err := windows.SecurityDescriptorFromString("O:BAD:P(A;;KA;;;SY)(A;;KA;;;BA)(A;;KR;;;AU)")
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if err := windows.SetSecurityInfo(windows.Handle(key), windows.SE_REGISTRY_KEY, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, owner, nil, dacl, nil); err != nil {
		return err
	}
	if err := key.SetStringValue("ServicePath", servicePath); err != nil {
		return err
	}
	return key.SetStringValue("ClientSHA256", clientHash)
}

func stagedSecureExecutable() (string, error) {
	programFiles, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return "", err
	}
	return filepath.Join(programFiles, "Sharkode", "Service", "Sharkode.exe"), nil
}

func createSecureDirectory(path string) error {
	const acl = "O:BAD:P(A;OICI;GA;;;SY)(A;OICI;GA;;;BA)(A;OICI;GRGX;;;AU)"
	sd, err := windows.SecurityDescriptorFromString(acl)
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	if err := windows.CreateDirectory(windows.StringToUTF16Ptr(path), &sa); err != nil && err != windows.ERROR_ALREADY_EXISTS {
		return err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if !sameSecurePath(path, resolved) {
		return fmt.Errorf("secure service directory must not be redirected: %s", path)
	}
	return protectedSecurePath(resolved)
}

func copySecureBinary(source, target, expectedHash string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	temp, err := os.CreateTemp(filepath.Dir(target), ".sharkode-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	sum := sha256.New()
	_, err = io.Copy(io.MultiWriter(temp, sum), in)
	if err := errors.Join(err, temp.Close()); err != nil {
		return err
	}
	if !sameSecureHash(hex.EncodeToString(sum.Sum(nil)), expectedHash) {
		return fmt.Errorf("source changed while staging %s", filepath.Base(target))
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return err
	}
	if err := windows.SetNamedSecurityInfo(temp.Name(), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, admins, nil, nil, nil); err != nil {
		return err
	}
	return os.Rename(temp.Name(), target)
}

func stageSecureService(exe, target, clientHash string) error {
	dir := filepath.Dir(target)
	for _, path := range []string{filepath.Dir(dir), dir} {
		if err := createSecureDirectory(path); err != nil {
			return err
		}
	}
	if helper := verifiedVideoHelper(); helper != "" {
		media := filepath.Join(dir, "media")
		if err := createSecureDirectory(media); err != nil {
			return err
		}
		if err := copySecureBinary(helper, filepath.Join(media, "sharkode-video.exe"), captureHelperSHA); err != nil {
			return err
		}
	}
	if err := copySecureBinary(exe, target, clientHash); err != nil {
		return err
	}
	return protectedSecurePath(target)
}

func removeSecureInstallInfo() error {
	_, installed := secureInstallInfo()
	if installed != "" {
		staged, err := stagedSecureExecutable()
		if err != nil {
			return err
		}
		if sameSecurePath(installed, staged) {
			dir := filepath.Dir(staged)
			resolved, err := filepath.EvalSymlinks(dir)
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			if err == nil {
				if !sameSecurePath(dir, resolved) {
					return fmt.Errorf("secure service directory must not be redirected: %s", dir)
				}
				if err := protectedSecurePath(resolved); err != nil {
					return err
				}
				if err := os.RemoveAll(resolved); err != nil {
					return err
				}
			}
		}
	}
	err := registry.DeleteKey(registry.LOCAL_MACHINE, secureInstallKey)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	return err
}
