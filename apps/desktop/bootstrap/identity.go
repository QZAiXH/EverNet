package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"

	core "github.com/QZAiXH/EverNet/core/go"
)

const identityTimeout = 60 * time.Second

const (
	matrixRequestFailed        = -32001
	matrixNoSession            = -32002
	matrixAuthenticationFailed = -32004
	matrixLogoutCleanupPending = -32014
	matrixKeyringLocked        = -32022
)

var errLocalKeyringLocked = errors.New("请先解锁电脑，再重试。")
var errKeyringLocked = errors.New("暂时无法读取登录信息，请解锁电脑后重试。")
var errMatrixSessionEnded = errors.New("Matrix 会话已退出")
var errHomeserverChanged = errors.New("Matrix 服务地址已变更，请确认后重试")
var errVerificationChanged = errors.New("Matrix 验证流程已变更")

type matrixCaller interface {
	Call(context.Context, string, any, any) error
}

type Homeserver struct {
	EffectiveURL     string     `json:"effectiveUrl"`
	DefaultURL       string     `json:"defaultUrl"`
	CustomURL        string     `json:"customUrl"`
	DisplayName      string     `json:"displayName"`
	RecoveryGuidance string     `json:"accountRecoveryGuidance"`
	RegistrationMode string     `json:"registrationMode"`
	UIAAStages       [][]string `json:"uiaaStages,omitempty"`
}

type Account struct {
	MXID                string `json:"mxid"`
	DeviceID            string `json:"deviceId"`
	DisplayName         string `json:"displayName"`
	VerificationState   string `json:"verificationState"`
	IsFirstDevice       bool   `json:"isFirstDevice"`
	CrossSigningReady   bool   `json:"crossSigningReady"`
	RecoveryState       string `json:"recoveryState"`
	BackupState         string `json:"backupState"`
	NeedsRecoveryPrompt bool   `json:"needsRecoveryPrompt"`
	HomeserverURL       string `json:"homeserverUrl,omitempty"`
}

type matrixAccount struct {
	Account
	Generation uint64 `json:"sessionGeneration"`
}

type DeviceInfo struct {
	DeviceID    string `json:"deviceId"`
	DisplayName string `json:"displayName"`
	IsCurrent   bool   `json:"isCurrent"`
	Verified    bool   `json:"verified"`
	LastSeenTs  *int64 `json:"lastSeenTs"`
}

type VerificationEmoji struct {
	Symbol      string `json:"symbol"`
	Description string `json:"description"`
}

type VerificationState struct {
	FlowID        string              `json:"flowId"`
	Stage         string              `json:"stage"`
	InitiatedHere bool                `json:"initiatedHere"`
	Emojis        []VerificationEmoji `json:"emojis,omitempty"`
	Decimals      []uint16            `json:"decimals,omitempty"`
}

type RecoveryRevealTicket struct {
	RevealToken string `json:"revealToken"`
}

func (v VerificationState) clone() VerificationState {
	v.Emojis = slices.Clone(v.Emojis)
	v.Decimals = slices.Clone(v.Decimals)
	return v
}

func cloneStages(stages [][]string) [][]string {
	result := slices.Clone(stages)
	for index := range result {
		result[index] = slices.Clone(result[index])
	}
	return result
}

func (b *BootstrapBridge) effectiveHomeserverLocked() string {
	if b.account != nil && b.account.HomeserverURL != "" {
		return b.account.HomeserverURL
	}
	if b.homeserver.CustomURL != "" {
		return b.homeserver.CustomURL
	}
	return b.homeserver.DefaultURL
}

func (b *BootstrapBridge) SetCustomHomeserver(rawURL string) (Snapshot, error) {
	if core.ValidateBootstrapURL(rawURL) != nil {
		return b.GetSnapshot(), errors.New("Matrix 服务地址无效")
	}
	return b.setCustomHomeserver(rawURL)
}

func (b *BootstrapBridge) ClearCustomHomeserver() (Snapshot, error) {
	return b.setCustomHomeserver("")
}

func (b *BootstrapBridge) setCustomHomeserver(rawURL string) (Snapshot, error) {
	b.operations.Lock()
	defer b.operations.Unlock()
	b.mu.Lock()
	active := b.account != nil
	confirmed := b.sessionStateLocked() == "ready"
	b.mu.Unlock()
	if active {
		return b.GetSnapshot(), errors.New("请先退出当前账号")
	}
	if !confirmed {
		return b.GetSnapshot(), errors.New("请先确认当前账号状态")
	}
	if err := persistCustomHomeserver(b.homeserverPath, rawURL); err != nil {
		return b.GetSnapshot(), errors.New("无法保存 Matrix 服务设置")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.homeserver.CustomURL = rawURL
	b.clearHomeserverProbeLocked()
	b.diagnostics.ServerConfigInvalid = b.diagnostics.Configuration == "valid" && b.effectiveHomeserverLocked() == ""
	b.requestProbeLocked()
	return b.snapshotLocked(), nil
}

func (b *BootstrapBridge) clearHomeserverProbeLocked() {
	b.probedURL = ""
	b.homeserver.RegistrationMode, b.homeserver.UIAAStages = "", nil
}

func (b *BootstrapBridge) ProbeHomeserver() (Snapshot, error) {
	return b.probeHomeserver(nil)
}

func (b *BootstrapBridge) ProbeHomeserverFor(homeserver string) (Snapshot, error) {
	return b.probeHomeserver(&homeserver)
}

func (b *BootstrapBridge) probeHomeserver(intended *string) (Snapshot, error) {
	started := time.Now()
	b.events.Probe("validate", started, nil)
	b.operations.Lock()
	defer b.operations.Unlock()
	b.mu.Lock()
	homeserver := b.effectiveHomeserverLocked()
	if intended != nil && *intended != homeserver {
		snapshot := b.snapshotLocked()
		b.mu.Unlock()
		b.events.Probe("state", started, errHomeserverChanged)
		return snapshot, errHomeserverChanged
	}
	b.clearHomeserverProbeLocked()
	b.mu.Unlock()
	if err := core.ValidateBootstrapURL(homeserver); err != nil {
		b.events.Probe("validate", started, err)
		return b.GetSnapshot(), errors.New("Matrix 服务地址无效")
	}
	var registration struct {
		Mode   string     `json:"registrationMode"`
		Stages [][]string `json:"uiaaStages"`
	}
	if err := b.callMatrix("auth.probe_homeserver", map[string]string{"homeserverUrl": homeserver}, &registration); err != nil {
		stage := "request"
		cause := err
		if errors.Is(err, errLocalKeyringLocked) {
			stage = "keyring"
		} else if errors.Is(err, errKeyringLocked) {
			cause = &core.HelperRPCError{Code: matrixKeyringLocked}
		}
		b.events.Probe(stage, started, cause)
		return b.GetSnapshot(), err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if homeserver == b.effectiveHomeserverLocked() {
		switch registration.Mode {
		case "open", "token", "disabled":
			b.probedURL = homeserver
			b.homeserver.RegistrationMode, b.homeserver.UIAAStages = registration.Mode, registration.Stages
			b.events.Probe("request", started, nil)
		default:
			b.events.Probe("request", started, core.ErrHelperProtocol)
		}
	} else {
		b.events.Probe("state", started, errHomeserverChanged)
	}
	return b.snapshotLocked(), nil
}

func (b *BootstrapBridge) SignIn(username, password string) (Account, error) {
	return b.authenticate(nil, "auth.login", username, password, "", "")
}

func (b *BootstrapBridge) SignInForHomeserver(homeserver, username, password string) (Account, error) {
	return b.authenticate(&homeserver, "auth.login", username, password, "", "")
}

func (b *BootstrapBridge) SignUp(username, password, displayName string) (Account, error) {
	return b.SignUpWithToken(username, password, displayName, "")
}

func (b *BootstrapBridge) SignUpWithToken(username, password, displayName, registrationToken string) (Account, error) {
	return b.authenticate(nil, "auth.register", username, password, displayName, registrationToken)
}

func (b *BootstrapBridge) SignUpForHomeserver(homeserver, username, password, displayName, registrationToken string) (Account, error) {
	return b.authenticate(&homeserver, "auth.register", username, password, displayName, registrationToken)
}

func (b *BootstrapBridge) authenticate(intended *string, method, username, password, displayName, registrationToken string) (Account, error) {
	username, displayName = strings.TrimSpace(username), strings.TrimSpace(displayName)
	if displayName == "" {
		displayName = username
	}
	if !validName(username) || !validName(displayName) || len(password) == 0 || len(password) > 4096 || len(registrationToken) > 4096 {
		return Account{}, errors.New("请检查填写的账号信息")
	}
	b.mu.Lock()
	ready := b.diagnostics.Readiness.connectionState() == "online"
	b.mu.Unlock()
	if !ready {
		return Account{}, errors.New("服务暂不可用，请重试后再登录")
	}
	b.operations.Lock()
	defer b.operations.Unlock()
	b.mu.Lock()
	homeserver := b.effectiveHomeserverLocked()
	if intended != nil && *intended != homeserver {
		b.mu.Unlock()
		return Account{}, errHomeserverChanged
	}
	ready = b.diagnostics.Readiness.connectionState() == "online" && b.account == nil
	if !ready || core.ValidateBootstrapURL(homeserver) != nil {
		b.mu.Unlock()
		return Account{}, errors.New("当前无法登录 Matrix 服务")
	}
	b.requireRestoreLocked()
	b.mu.Unlock()
	params := map[string]string{"homeserverUrl": homeserver, "username": username, "password": password}
	if method == "auth.register" {
		params["displayName"], params["registrationToken"] = displayName, registrationToken
	}
	var account matrixAccount
	if err := b.callMatrix(method, params, &account); err != nil {
		b.Retry()
		return Account{}, err
	}
	if account.MXID == "" || account.DeviceID == "" {
		return Account{}, core.ErrHelperProtocol
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.confirmAccountLocked(&account) {
		return Account{}, errMatrixSessionEnded
	}
	b.startS3Locked()
	return account.Account, nil
}

func validName(value string) bool {
	return value != "" && len([]rune(value)) <= 64 && !strings.ContainsFunc(value, unicode.IsControl)
}

func (b *BootstrapBridge) SignOut() error {
	b.operations.Lock()
	defer b.operations.Unlock()
	b.mu.Lock()
	needsRestore := b.restoreBeforeLogoutLocked()
	b.mu.Unlock()
	var restoreErr error
	if needsRestore {
		restoreErr = b.restoreSession()
	}
	b.mu.Lock()
	required, restoreErr := b.logoutRequiredLocked(restoreErr)
	if !required {
		b.mu.Unlock()
		return restoreErr
	}
	session, withdrawal := b.s2, b.s2Withdrawal
	generation := b.sessionGeneration
	b.s3Suspended = true
	b.endS3Locked()
	b.mu.Unlock()
	if session != nil {
		withdrawal = session.serviceWithdrawal()
	}
	var discard context.CancelFunc
	var closeServices func() error
	var preparationErr error
	if withdrawal != nil {
		var ctx context.Context
		ctx, discard = context.WithCancel(b.ctx)
		defer discard()
		closeServices, preparationErr = withdrawal.client.PrepareServiceClosures(ctx, withdrawal.deviceRef, withdrawal.resources)
	}
	var result struct {
		LoggedOut bool `json:"loggedOut"`
	}
	err := b.callMatrix("auth.logout", nil, &result)
	if err == nil && !result.LoggedOut {
		err = core.ErrHelperProtocol
	}
	b.mu.Lock()
	ended := b.finishLogoutLocked(err, generation, withdrawal)
	b.mu.Unlock()
	if ended {
		b.finishUnlock()
		var closeErr error
		if closeServices != nil {
			closeErr = closeServices()
			if closeErr == nil && preparationErr == nil {
				for _, resource := range withdrawal.resources {
					acknowledgeWithdrawal(withdrawal.cache, withdrawal.deviceRef, resource)
				}
			}
		}
		if preparationErr != nil || closeErr != nil {
			slog.Warn("退出已确认，部分已发布服务未确认关闭")
		}
	}
	if discard != nil {
		discard()
	}
	b.s2Sessions.Wait()
	return err
}

func (b *BootstrapBridge) ListDevices() ([]DeviceInfo, error) {
	return bridgeCall[[]DeviceInfo](b, "devices.list", nil)
}

func (b *BootstrapBridge) RequestSelfVerification() (VerificationState, error) {
	return b.updateVerification("verification.request_self", "")
}

func (b *BootstrapBridge) AcceptVerification(flowID string) (VerificationState, error) {
	return b.updateVerification("verification.accept", flowID)
}

func (b *BootstrapBridge) StartSasVerification(flowID string) (VerificationState, error) {
	return b.updateVerification("verification.start_sas", flowID)
}

func (b *BootstrapBridge) ConfirmSasVerification(flowID string) (VerificationState, error) {
	return b.updateVerification("verification.confirm_sas", flowID)
}

func (b *BootstrapBridge) MismatchSasVerification(flowID string) (VerificationState, error) {
	return b.updateVerification("verification.mismatch_sas", flowID)
}

func (b *BootstrapBridge) CancelVerification(flowID string) (VerificationState, error) {
	return b.updateVerification("verification.cancel", flowID)
}

func (b *BootstrapBridge) updateVerification(method, flowID string) (VerificationState, error) {
	b.operations.Lock()
	defer b.operations.Unlock()
	request := method == "verification.request_self"
	var params any
	if !request {
		params = map[string]string{"flowId": flowID}
	}
	b.mu.Lock()
	generation, revision := b.sessionGeneration, b.sessionRevision
	account, startingFlow := b.account, b.verification
	b.mu.Unlock()
	var state VerificationState
	if err := b.callMatrix(method, params, &state); err != nil {
		return VerificationState{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if account == nil || !b.currentGenerationLocked(generation) {
		return VerificationState{}, errMatrixSessionEnded
	}
	current := b.verification
	if state.FlowID == "" || (!request && state.FlowID != flowID) ||
		(current != nil && current.FlowID != state.FlowID &&
			(!request || startingFlow == nil || current.FlowID != startingFlow.FlowID)) {
		return VerificationState{}, errVerificationChanged
	}
	if b.sessionRevision != revision {
		completed := method == "verification.confirm_sas" && startingFlow != nil && startingFlow.FlowID == flowID &&
			current != nil && current.FlowID == flowID && (state.Stage == "done" || current.Stage == "done")
		upgraded := b.sessionRevision == revision+1 && account.VerificationState != "verified" &&
			b.account.VerificationState == "verified" && b.account.MXID == account.MXID && b.account.DeviceID == account.DeviceID
		if !completed || !upgraded {
			return VerificationState{}, errVerificationChanged
		}
	}
	if current != nil && current.FlowID == state.FlowID && verificationProgress(current.Stage) == 6 {
		return current.clone(), nil
	}
	state.InitiatedHere = request
	b.setVerificationLocked(state)
	if b.verification != nil && b.verification.FlowID == state.FlowID {
		state = b.verification.clone()
	}
	return state, nil
}

func (b *BootstrapBridge) SetupRecoveryKey() (RecoveryRevealTicket, error) {
	return recoveryRevealCall[RecoveryRevealTicket](b, "recovery.setup", nil)
}

func (b *BootstrapBridge) ResetRecoveryKey() (RecoveryRevealTicket, error) {
	return recoveryRevealCall[RecoveryRevealTicket](b, "recovery.reset_key", nil)
}

func (b *BootstrapBridge) ClaimOneTimeRecoveryKey(revealToken string) (string, error) {
	type claimedKey struct {
		Key string `json:"recoveryKey"`
	}
	result, err := recoveryRevealCall[claimedKey](b, "recovery.claim_one_time_key", map[string]string{"revealToken": revealToken})
	if err != nil {
		return "", err
	}
	return result.Key, nil
}

func recoveryRevealCall[Result any](b *BootstrapBridge, method string, params any) (Result, error) {
	b.operations.Lock()
	defer b.operations.Unlock()
	var zero Result
	b.mu.Lock()
	revision := b.sessionRevision
	verified := b.verifiedLocked()
	b.mu.Unlock()
	if !verified {
		return zero, errMatrixSessionEnded
	}
	var result Result
	if err := b.callMatrix(method, params, &result); err != nil {
		return zero, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sessionRevision != revision || !b.verifiedLocked() {
		return zero, errMatrixSessionEnded
	}
	return result, nil
}

func (b *BootstrapBridge) RecoverWithKey(recoveryKey string) (Account, error) {
	return b.updateAccount("recovery.recover_with_key", map[string]string{"recoveryKey": recoveryKey})
}

func (b *BootstrapBridge) ResetCryptoIdentity(password string) (Account, error) {
	return b.updateAccount("recovery.reset_identity", map[string]string{"password": password})
}

func (b *BootstrapBridge) DismissFirstDeviceRecoveryPrompt() (Snapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.account == nil {
		return b.snapshotLocked(), errors.New("当前没有 Matrix 会话")
	}
	b.promptDismissed = true
	return b.snapshotLocked(), nil
}

func bridgeCall[Result any](b *BootstrapBridge, method string, params any) (Result, error) {
	b.operations.Lock()
	defer b.operations.Unlock()
	var result Result
	err := b.callMatrix(method, params, &result)
	return result, err
}

func (b *BootstrapBridge) updateAccount(method string, params any) (Account, error) {
	b.operations.Lock()
	defer b.operations.Unlock()
	b.mu.Lock()
	revision := b.sessionRevision
	resetting := method == "recovery.reset_identity"
	if resetting {
		b.s3Suspended = true
		b.endS3Locked()
	}
	b.mu.Unlock()
	if resetting {
		defer func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.s3Suspended = false
			b.startS3Locked()
		}()
	}
	var account matrixAccount
	err := b.callMatrix(method, params, &account)
	if resetting {
		b.resolveIdentityReset(err)
	}
	if err != nil {
		return Account{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sessionRevision != revision && (b.account == nil || b.sessionGeneration != account.Generation ||
		b.account.VerificationState != account.VerificationState) {
		return Account{}, errMatrixSessionEnded
	}
	if !b.setAccountLocked(&account) {
		return Account{}, errMatrixSessionEnded
	}
	if resetting && account.VerificationState == "verified" && managedS3Homeserver(account.HomeserverURL, b.homeserver.DefaultURL) {
		// Resolve the new master key before restarting business sessions. If the
		// service is unavailable, registration reads retry the unresolved reset.
		revision = b.sessionRevision
		b.blockS3Locked()
		b.mu.Unlock()
		registration := s2CallLocked(b, false, &revision, b.registerS2Device)
		b.mu.Lock()
		if !b.currentRevisionLocked(revision) {
			return Account{}, errMatrixSessionEnded
		}
		if !registration.OK {
			b.pendingIdentityResetReason = registration.Reason
		}
	}
	account.NeedsRecoveryPrompt = account.NeedsRecoveryPrompt && !b.promptDismissed
	return account.Account, nil
}

func (b *BootstrapBridge) callMatrix(method string, params, result any) error {
	b.mu.Lock()
	matrix, ctx := b.matrix, b.ctx
	b.mu.Unlock()
	if matrix == nil {
		return core.ErrHelperStart
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, identityTimeout)
	defer cancel()
	if !b.canCallMatrix(method) {
		return errLocalKeyringLocked
	}
	err := matrix.Call(ctx, method, params, result)
	if rpc, ok := errors.AsType[*core.HelperRPCError](err); ok && rpc.Code == matrixKeyringLocked {
		b.setKeyring("awaiting_unlock")
		return errKeyringLocked
	}
	return err
}

func (b *BootstrapBridge) handleNotification(source *core.Helper, event core.HelperNotification) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.matrix != source {
		return
	}
	if event.Method == "event.session_changed" {
		var state struct {
			matrixAccount
			LoggedOut bool `json:"loggedOut"`
		}
		if json.Unmarshal(event.Params, &state) != nil {
			return
		}
		if b.s3 != nil {
			b.s3Core.ObserveHelperNotification(b.s3.generation, event)
		}
		b.observeSessionLocked(&state.matrixAccount, state.LoggedOut)
		return
	}
	if b.account == nil {
		return
	}
	switch event.Method {
	case "event.devices_changed":
		b.devicesRevision++
	case "event.verification_updated":
		var state struct {
			VerificationState
			Generation uint64 `json:"sessionGeneration"`
		}
		if json.Unmarshal(event.Params, &state) == nil && state.Generation == b.sessionGeneration {
			b.setVerificationLocked(state.VerificationState)
		}
	case "event.backup_state_changed":
		var state struct {
			BackupState string `json:"backupState"`
			Generation  uint64 `json:"sessionGeneration"`
		}
		if json.Unmarshal(event.Params, &state) == nil && state.Generation == b.sessionGeneration {
			switch state.BackupState {
			case "disabled", "enabling", "enabled", "incomplete", "error":
				b.account.BackupState = state.BackupState
			}
		}
	}
}

func (b *BootstrapBridge) setVerificationLocked(state VerificationState) {
	if state.FlowID == "" {
		return
	}
	state.InitiatedHere = state.InitiatedHere || state.Stage == "created"
	if previous := b.verification; previous != nil {
		if previous.FlowID == state.FlowID {
			if verificationProgress(state.Stage) < verificationProgress(previous.Stage) {
				previous.InitiatedHere = previous.InitiatedHere || state.InitiatedHere
				return
			}
			state.InitiatedHere = state.InitiatedHere || previous.InitiatedHere
		} else if !state.InitiatedHere && state.Stage != "requested" {
			return
		}
	}
	state = state.clone()
	b.verification = &state
}

func verificationProgress(stage string) int {
	switch stage {
	case "created", "requested":
		return 1
	case "ready":
		return 2
	case "started":
		return 3
	case "keys_exchanged":
		return 4
	case "confirmed":
		return 5
	case "done", "cancelled", "error":
		return 6
	default:
		return 0
	}
}
