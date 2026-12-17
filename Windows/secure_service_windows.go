//go:build windows

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	secureServiceName        = "SharkodeSecureDesktop"
	secureServiceDisplay     = "Sharkode Secure Desktop Helper"
	secureServiceDescription = "Enables Sharkode remote view and unlock on Windows lock screen and secure desktop."
	secureServiceWait        = 12 * time.Second
	secureSASPolicyPath      = "SOFTWARE\\Microsoft\\Windows\\CurrentVersion\\Policies\\System"
	secureSASPolicyValue     = "SoftwareSASGeneration"
)

func querySecureService() (secureServiceState, uint32, error) {
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return stopped, 0, err
	}
	defer windows.CloseServiceHandle(scm)
	handle, err := windows.OpenService(scm, windows.StringToUTF16Ptr(secureServiceName), windows.SERVICE_QUERY_STATUS)
	if err == windows.ERROR_SERVICE_DOES_NOT_EXIST {
		return notInstalled, 0, nil
	}
	if err != nil {
		return stopped, 0, err
	}
	defer windows.CloseServiceHandle(handle)
	var status windows.SERVICE_STATUS_PROCESS
	var size uint32
	if err := windows.QueryServiceStatusEx(handle, windows.SC_STATUS_PROCESS_INFO, (*byte)(unsafe.Pointer(&status)), uint32(unsafe.Sizeof(status)), &size); err != nil {
		return stopped, 0, err
	}
	if status.CurrentState == windows.SERVICE_RUNNING {
		return running, status.ProcessId, nil
	}
	return stopped, 0, nil
}

func serviceStatus() secureServiceState {
	state, _, err := querySecureService()
	if err != nil || state == notInstalled {
		return state
	}
	clientHash, servicePath := secureInstallInfo()
	if clientHash == "" {
		return state
	}
	image, err := currentSecureImage()
	if err == nil && !sameSecurePath(image.path, servicePath) && !sameSecureHash(image.sum, clientHash) {
		return outdated
	}
	return state
}

// A LocalSystem service must start only from an administrator-controlled tree.
// Check ownership and write grants along the resolved path to the executable.
func protectedSecurePath(path string) error {
	const deleteChild = 0x40 // FILE_DELETE_CHILD
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	root := filepath.VolumeName(path) + "\\"
	if windows.GetDriveType(windows.StringToUTF16Ptr(root)) != windows.DRIVE_FIXED {
		return errors.New("secure desktop requires an installation on a local fixed drive")
	}
	for p := path; ; p = filepath.Dir(p) {
		sd, err := windows.GetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			return err
		}
		trusted := func(sid *windows.SID) bool {
			return sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
				sid.String() == "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464" // TrustedInstaller
		}
		owner, _, err := sd.Owner()
		if err != nil {
			return err
		}
		if owner == nil || !trusted(owner) {
			return fmt.Errorf("secure desktop requires an administrator-owned installation path: %s", p)
		}
		acl, _, err := sd.DACL()
		if err != nil {
			return err
		}
		if acl == nil {
			return fmt.Errorf("secure desktop requires a protected installation path: %s", p)
		}
		write := windows.ACCESS_MASK(windows.GENERIC_WRITE | windows.GENERIC_ALL | windows.WRITE_DAC | windows.WRITE_OWNER | windows.DELETE | windows.FILE_WRITE_ATTRIBUTES | deleteChild)
		if p == path || (!info.IsDir() && p == filepath.Dir(path)) {
			write |= windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA
		}
		for i := uint32(0); i < uint32(acl.AceCount); i++ {
			var ace *windows.ACCESS_ALLOWED_ACE
			if err := windows.GetAce(acl, i, &ace); err != nil {
				return err
			}
			if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
				continue
			}
			switch ace.Header.AceType {
			case windows.ACCESS_ALLOWED_ACE_TYPE:
				if ace.Mask&write != 0 && !trusted((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
					return fmt.Errorf("secure desktop requires a protected installation path: %s", p)
				}
			case windows.ACCESS_DENIED_ACE_TYPE:
			default:
				return fmt.Errorf("unsupported installation ACL at %s", p)
			}
		}
		if filepath.Dir(p) == p {
			return nil
		}
	}
}

func secureExecutable() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

func secureServiceCommand(exe string) string {
	return windows.ComposeCommandLine([]string{exe, "--service"})
}

func installSecureService() error {
	exe, err := secureExecutable()
	if err != nil {
		return err
	}
	clientHash, err := secureFileSHA256(exe)
	if err != nil {
		return err
	}
	target := exe
	stage := protectedSecurePath(exe) != nil
	if stage {
		target, err = stagedSecureExecutable()
		if err != nil {
			return err
		}
	}
	scm, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer scm.Disconnect()
	cfg := mgr.Config{ServiceType: windows.SERVICE_WIN32_OWN_PROCESS, StartType: mgr.StartAutomatic,
		ErrorControl: mgr.ErrorNormal, DisplayName: secureServiceDisplay, Description: secureServiceDescription,
		BinaryPathName: secureServiceCommand(target)}
	service, err := scm.OpenService(secureServiceName)
	created := err == windows.ERROR_SERVICE_DOES_NOT_EXIST
	if err != nil && !created {
		return err
	}
	if !created {
		defer service.Close()
		old, err := service.Config()
		if err != nil {
			return err
		}
		switch strings.ToLower(old.ServiceStartName) {
		case "", "localsystem", `.\localsystem`:
		default:
			cfg.ServiceStartName = "LocalSystem"
		}
		if stage || old.BinaryPathName != cfg.BinaryPathName || cfg.ServiceStartName != "" {
			if err := stopSecureService(service); err != nil {
				return err
			}
		}
	}
	if stage {
		if err := stageSecureService(exe, target, clientHash); err != nil {
			return err
		}
	}
	if created {
		service, err = scm.CreateService(secureServiceName, target, cfg, "--service")
		if err != nil {
			return err
		}
		defer service.Close()
	} else if err := service.UpdateConfig(cfg); err != nil {
		return err
	}
	if err := writeSecureInstallInfo(clientHash, target); err != nil {
		if created {
			err = errors.Join(err, service.Delete())
		}
		return err
	}
	if err := enableSecureSAS(); err != nil {
		return err
	}
	return startSecureServiceHandle(service)
}

func enableSecureSAS() error {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, secureSASPolicyPath, registry.QUERY_VALUE|registry.SET_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return err
	}
	defer key.Close()
	policy, kind, err := key.GetIntegerValue(secureSASPolicyValue)
	if err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	if err == nil && kind != registry.DWORD {
		return errors.New("SoftwareSASGeneration must be a DWORD")
	}
	if policy == 0 {
		return key.SetDWordValue(secureSASPolicyValue, 1)
	}
	return nil
}

func sendSecureSAS() error {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, secureSASPolicyPath, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return err
	}
	defer key.Close()
	policy, kind, err := key.GetIntegerValue(secureSASPolicyValue)
	if err != nil {
		return err
	}
	if kind != registry.DWORD || (policy != 1 && policy != 3) {
		return errors.New("Windows policy does not allow services to send Ctrl+Alt+Del")
	}
	sas := windows.NewLazySystemDLL("sas.dll").NewProc("SendSAS")
	if err := sas.Find(); err != nil {
		return err
	}
	sas.Call(0)
	return nil
}

func uninstallSecureService() error {
	scm, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer scm.Disconnect()
	service, err := scm.OpenService(secureServiceName)
	if err == windows.ERROR_SERVICE_DOES_NOT_EXIST {
		return removeSecureInstallInfo()
	}
	if err != nil {
		return err
	}
	defer service.Close()
	if err := stopSecureService(service); err != nil {
		return err
	}
	if err := service.Delete(); err != nil && err != windows.ERROR_SERVICE_MARKED_FOR_DELETE {
		return err
	}
	return removeSecureInstallInfo()
}

func startSecureService() error {
	scm, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer scm.Disconnect()
	service, err := scm.OpenService(secureServiceName)
	if err != nil {
		return err
	}
	defer service.Close()
	return startSecureServiceHandle(service)
}

func startSecureServiceHandle(service *mgr.Service) error {
	status, err := service.Query()
	if err != nil || status.State == svc.Running {
		return err
	}
	if status.State == svc.StopPending {
		if err := waitSecureService(service, svc.Stopped); err != nil {
			return err
		}
	}
	if status.State != svc.StartPending {
		if err := service.Start(); err != nil && err != windows.ERROR_SERVICE_ALREADY_RUNNING {
			return err
		}
	}
	return waitSecureService(service, svc.Running)
}

func stopSecureService(service *mgr.Service) error {
	status, err := service.Query()
	if err != nil || status.State == svc.Stopped {
		return err
	}
	if status.State != svc.StopPending {
		if _, err := service.Control(svc.Stop); err != nil && err != windows.ERROR_SERVICE_NOT_ACTIVE {
			return err
		}
	}
	return waitSecureService(service, svc.Stopped)
}

func waitSecureService(service *mgr.Service, want svc.State) error {
	for until := time.Now().Add(secureServiceWait); time.Now().Before(until); time.Sleep(100 * time.Millisecond) {
		status, err := service.Query()
		if err != nil || status.State == want {
			return err
		}
		if want == svc.Running && status.State == svc.Stopped {
			return fmt.Errorf("secure desktop service stopped during startup (Windows error %d, service error %d)", status.Win32ExitCode, status.ServiceSpecificExitCode)
		}
	}
	return fmt.Errorf("secure desktop service did not reach state %d", want)
}

func launchElevatedServiceAction(action string) error {
	switch action {
	case "install-service", "uninstall-service", "start-service":
	case "--install-service", "--uninstall-service", "--start-service":
		action = strings.TrimPrefix(action, "--")
	default:
		return errors.New("invalid secure service action")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, windows.StringToUTF16Ptr("runas"), windows.StringToUTF16Ptr(exe), windows.StringToUTF16Ptr("--"+action), nil, windows.SW_SHOWNORMAL)
}

func validSecureSession(session uint32) bool { return session != 0 && session != ^uint32(0) }

func sameSecureClient(exe, expected, clientHash string, session, active uint32) bool {
	if !validSecureSession(session) || session != active || exe == "" {
		return false
	}
	if sameSecurePath(exe, expected) {
		return true
	}
	if clientHash == "" {
		return false
	}
	sum, err := secureFileSHA256(exe)
	return err == nil && sameSecureHash(sum, clientHash)
}

func authenticateSecureClient(pipe windows.Handle, expected, clientHash string) (session uint32, elevated, authorized bool) {
	var pid uint32
	if windows.GetNamedPipeClientProcessId(pipe, &pid) != nil {
		return 0, false, false
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, false, false
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	if windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token) != nil {
		return 0, false, false
	}
	defer token.Close()
	var size uint32
	if windows.GetTokenInformation(token, windows.TokenSessionId, (*byte)(unsafe.Pointer(&session)), 4, &size) != nil {
		return 0, false, false
	}
	path := make([]uint16, 32768)
	size = uint32(len(path))
	if windows.QueryFullProcessImageName(process, 0, &path[0], &size) != nil {
		return 0, false, false
	}
	resolved, err := filepath.EvalSymlinks(windows.UTF16ToString(path[:size]))
	return session, token.IsElevated(), err == nil && sameSecureClient(resolved, expected, clientHash, session, windows.WTSGetActiveConsoleSessionId())
}

type secureService struct{}

func runSecureService() error { return svc.Run(secureServiceName, secureService{}) }

func (secureService) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	exe, err := secureExecutable()
	if err != nil || protectedSecurePath(exe) != nil {
		return false, uint32(windows.ERROR_ACCESS_DENIED)
	}
	if err := enableSecureTCB(); err != nil {
		return false, uint32(windows.ERROR_PRIVILEGE_NOT_HELD)
	}
	pipe, err := makeSecurePipe(secureServicePipe, secureServiceACL, true)
	if err != nil {
		return false, uint32(windows.ERROR_OPEN_FAILED)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	broker := &secureBroker{exe: exe}
	clientHash, _ := secureInstallInfo()
	defer broker.stop()
	done := make(chan error, 1)
	go func() {
		done <- serveSecurePipe(ctx, secureServicePipe, secureServiceACL, pipe, func(ctx context.Context, pipe windows.Handle, conn *os.File) {
			session, elevated, authorized := authenticateSecureClient(pipe, exe, clientHash)
			if !authorized {
				return
			}
			securePipeRequest(ctx, conn, func(ctx context.Context, req secureRequest, emit func(secureResponse) error) error {
				// The caller cannot set the helper's privilege scope.
				req.AllowUnlockedSecure = elevated
				return broker.forward(ctx, session, req, emit)
			})
		})
	}()
	current := svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown | svc.AcceptSessionChange}
	status <- current
	for {
		select {
		case <-done:
			return false, uint32(windows.ERROR_BROKEN_PIPE)
		case request := <-requests:
			switch request.Cmd {
			case svc.Interrogate:
				status <- current
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				cancel()
				<-done
				return false, 0
			case svc.SessionChange:
				active := windows.WTSGetActiveConsoleSessionId()
				// x/sys relays EventData after the SCM callback returns. Use the
				// event as a signal to sample the active session without that pointer.
				switch request.EventType {
				case windows.WTS_SESSION_LOCK:
					if validSecureSession(active) && sessionLocked(active) {
						broker.lockedSession.Store(active)
					}
				case windows.WTS_SESSION_UNLOCK, windows.WTS_CONSOLE_DISCONNECT, windows.WTS_SESSION_LOGOFF:
					broker.lockedSession.Store(0)
				}
				broker.stopInactive()
			}
		}
	}
}

func enableSecureTCB() error {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES, &token); err != nil {
		return err
	}
	defer token.Close()
	priv := windows.Tokenprivileges{PrivilegeCount: 1}
	if err := windows.LookupPrivilegeValue(nil, windows.StringToUTF16Ptr("SeTcbPrivilege"), &priv.Privileges[0].Luid); err != nil {
		return err
	}
	priv.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
	return windows.AdjustTokenPrivileges(token, false, &priv, 0, nil, nil)
}

type secureBootstrap struct {
	Pipe      string
	Token     [32]byte
	ParentPID uint32
}

type secureHelperProcess struct {
	process      windows.Handle
	pid, session uint32
	config       secureBootstrap
}

type secureBroker struct {
	exe           string
	mu            sync.Mutex
	helper        *secureHelperProcess
	lockedSession atomic.Uint32
}

func (b *secureBroker) stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopHelper()
}

func (b *secureBroker) stopInactive() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.helper != nil && b.helper.session != windows.WTSGetActiveConsoleSessionId() {
		b.stopHelper()
	}
}

func (b *secureBroker) stopHelper() {
	if b.helper != nil {
		_ = windows.TerminateProcess(b.helper.process, 0)
		_, _ = windows.WaitForSingleObject(b.helper.process, 3000)
		_ = windows.CloseHandle(b.helper.process)
		b.helper = nil
	}
}

func (b *secureBroker) helperFor(ctx context.Context, session uint32) (secureHelperProcess, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return secureHelperProcess{}, err
	}
	if !validSecureSession(session) || windows.WTSGetActiveConsoleSessionId() != session {
		return secureHelperProcess{}, errSecureUnavailable
	}
	if b.helper != nil && b.helper.session == session {
		if state, err := windows.WaitForSingleObject(b.helper.process, 0); err == nil && state == uint32(windows.WAIT_TIMEOUT) {
			return *b.helper, nil
		}
	}
	b.stopHelper()
	helper, err := spawnSecureHelper(ctx, b.exe, session)
	if err != nil {
		return secureHelperProcess{}, err
	}
	b.helper = helper
	return *helper, nil
}

func (b *secureBroker) forward(ctx context.Context, session uint32, req secureRequest, emit func(secureResponse) error) error {
	helper, err := b.helperFor(ctx, session)
	if err != nil {
		return err
	}
	conn, err := dialSecurePipe(ctx, helper.config.Pipe, helper.pid)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if _, err := conn.Write(helper.config.Token[:]); err != nil {
		return err
	}
	if err := writeSecureFrame(conn, req); err != nil {
		return err
	}
	for {
		var reply secureResponse
		if err := readSecureFrame(conn, &reply); err != nil {
			return err
		}
		if reply.Kind == "secureAttention" {
			if ctx.Err() != nil || session != windows.WTSGetActiveConsoleSessionId() || (!req.AllowUnlockedSecure && !sessionLocked(session)) {
				return errSecureUnavailable
			}
			if err := sendSecureSAS(); err != nil {
				return err
			}
			reply = secureResponse{Kind: "control", OK: true}
		}
		if reply.Status != nil && reply.Status.SecureDesktop && !req.AllowUnlockedSecure {
			locked, err := querySessionLock(session)
			if err != nil {
				// The notification fallback is advisory. Capture, control and SAS
				// all require live confirmation before acting.
				locked = b.lockedSession.Load() == session
			}
			reply.Status.SecureDesktop = locked
		}
		if err := emit(reply); err != nil || reply.Kind != "frame" {
			return err
		}
	}
}

func spawnSecureHelper(ctx context.Context, exe string, session uint32) (*secureHelperProcess, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	privateName := secureHelperPrefix + hex.EncodeToString(randBytes(16))
	config := secureBootstrap{Pipe: privateName, ParentPID: windows.GetCurrentProcessId()}
	copy(config.Token[:], randBytes(len(config.Token)))
	bootstrap := privateName + ".bootstrap"
	pipe, err := makeSecurePipe(bootstrap, secureSystemACL, true)
	if err != nil {
		return nil, err
	}
	defer func() {
		if pipe != windows.InvalidHandle {
			_ = windows.CloseHandle(pipe)
		}
	}()
	var self, primary windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY, &self); err != nil {
		return nil, err
	}
	defer self.Close()
	if err := windows.DuplicateTokenEx(self, windows.MAXIMUM_ALLOWED, nil, windows.SecurityImpersonation, windows.TokenPrimary, &primary); err != nil {
		return nil, err
	}
	defer primary.Close()
	if err := windows.SetTokenInformation(primary, windows.TokenSessionId, (*byte)(unsafe.Pointer(&session)), 4); err != nil {
		return nil, err
	}
	var env *uint16
	if err := windows.CreateEnvironmentBlock(&env, primary, false); err != nil {
		return nil, err
	}
	defer windows.DestroyEnvironmentBlock(env)
	start := windows.StartupInfo{Cb: uint32(unsafe.Sizeof(windows.StartupInfo{})), Desktop: windows.StringToUTF16Ptr("winsta0\\default")}
	cmd := windows.ComposeCommandLine([]string{exe, "--secure-helper", bootstrap})
	var child windows.ProcessInformation
	if err := windows.CreateProcessAsUser(primary, windows.StringToUTF16Ptr(exe), windows.StringToUTF16Ptr(cmd), nil, nil, false,
		windows.CREATE_NO_WINDOW|windows.CREATE_UNICODE_ENVIRONMENT, env, windows.StringToUTF16Ptr(filepath.Dir(exe)), &start, &child); err != nil {
		return nil, err
	}
	windows.CloseHandle(child.Thread)
	started := false
	defer func() {
		if !started {
			_ = windows.TerminateProcess(child.Process, 1)
			_ = windows.CloseHandle(child.Process)
		}
	}()
	if err := acceptSecurePipe(ctx, pipe); err != nil {
		return nil, err
	}
	var clientPID uint32
	if windows.GetNamedPipeClientProcessId(pipe, &clientPID) != nil || clientPID != child.ProcessId {
		return nil, errors.New("unexpected secure helper bootstrap client")
	}
	conn := os.NewFile(uintptr(pipe), bootstrap)
	pipe = windows.InvalidHandle
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if err := writeSecureFrame(conn, config); err != nil {
		return nil, err
	}
	var reply secureResponse
	if err := readSecureFrame(conn, &reply); err != nil {
		return nil, err
	}
	if !reply.OK {
		return nil, errSecureUnavailable
	}
	started = true
	return &secureHelperProcess{process: child.Process, pid: child.ProcessId, session: session, config: config}, nil
}

func randBytes(size int) []byte {
	key := make([]byte, size)
	// Go 1.26's crypto/rand.Read fills the buffer or terminates the process.
	rand.Read(key)
	return key
}
