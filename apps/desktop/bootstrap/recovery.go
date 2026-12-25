package bootstrap

import (
	"errors"
	"slices"

	core "github.com/QZAiXH/EverNet/core/go"
)

func (b *BootstrapBridge) ResetLoginPassword(mxid, token, newPassword string, signOutOtherDevices bool) error {
	b.operations.Lock()
	defer b.operations.Unlock()
	b.mu.Lock()
	origin, ctx := b.s2Config.origin, b.ctx
	ready := b.account == nil && b.logout == logoutIdle && !b.restoring && managedS3Homeserver(b.effectiveHomeserverLocked(), b.homeserver.DefaultURL)
	b.mu.Unlock()
	if !ready {
		b.events.Host("LOGIN_RESET_UNCONFIRMED")
		return errors.New("请先回到默认服务器的登录页再重设密码")
	}
	client, err := core.NewControlPlaneClient(origin, identityTimeout)
	if err == nil {
		defer client.Close()
		err = client.ResetLoginPassword(ctx, mxid, token, newPassword, signOutOtherDevices)
	}
	if errors.Is(err, core.ErrLoginRecoveryInvalid) {
		b.events.Host("REASON_LOGIN_RECOVERY_INVALID")
		return err
	}
	if failure, ok := errors.AsType[*core.HTTPError](err); ok && failure.Reason != "" {
		b.events.Host(failure.Reason)
		return errors.New(failure.Reason)
	}
	if err != nil {
		b.events.Host("LOGIN_RESET_UNCONFIRMED")
		return errors.New("无法确认密码是否已重设，请尝试登录或联系管理员")
	}
	return nil
}

func (b *BootstrapBridge) DeleteDevice(deviceID, password string) ([]DeviceInfo, error) {
	return b.signOutDevice(deviceID, password, false)
}

var errDevicePasswordRequired = errors.New("聊天服务器要求重新验证，请输入密码完成注销")

func (b *BootstrapBridge) RetryDeviceSignOut(deviceID string) ([]DeviceInfo, error) {
	return b.signOutDevice(deviceID, "", true)
}

func (b *BootstrapBridge) signOutDevice(deviceID, password string, retryOnly bool) (devices []DeviceInfo, err error) {
	failure := "DEVICE_SIGN_OUT_FAILED"
	defer func() {
		if err != nil {
			b.events.Host(failure)
		}
	}()
	b.operations.Lock()
	defer b.operations.Unlock()
	b.mu.Lock()
	if b.account == nil || b.logout != logoutIdle || b.restoring || b.account.VerificationState != "verified" ||
		!managedS3Homeserver(b.account.HomeserverURL, b.homeserver.DefaultURL) {
		b.mu.Unlock()
		return nil, errMatrixSessionEnded
	}
	revision, generation := b.sessionRevision, b.generation
	pending := slices.Contains(b.pendingMatrixSignOuts, deviceID)
	current := b.account.DeviceID
	b.mu.Unlock()
	if deviceID == "" || deviceID == current || (!retryOnly && password == "") || (retryOnly && !pending) {
		return nil, errors.New("请核对要注销的设备和密码")
	}
	params := map[string]any{"deviceId": deviceID, "sessionGeneration": generation}
	method := "devices.retry_delete"
	if !retryOnly {
		method = "devices.delete"
		params["password"] = password
	}
	if !pending {
		var confirmed bool
		if err := b.callMatrix("devices.confirm_password", params, &confirmed); err != nil {
			return nil, err
		}
		if !confirmed {
			return nil, errors.New("请重新确认密码")
		}
		receipt := s2CallLocked(b, false, &revision, func(session *s2Session) (struct{}, error) {
			return struct{}{}, session.client.RevokeDevice(session.ctx, deviceID)
		})
		if !receipt.OK {
			return nil, errors.New("未确认业务权限已撤销，请稍后重试")
		}
	}
	b.mu.Lock()
	if b.sessionRevision != revision || b.logout != logoutIdle {
		b.mu.Unlock()
		return nil, errMatrixSessionEnded
	}
	// From this point the revocation is final. Keep only the target ID for retry.
	if !pending {
		b.pendingMatrixSignOuts = append(b.pendingMatrixSignOuts, deviceID)
	}
	b.mu.Unlock()
	failure = "DEVICE_SIGN_OUT_PENDING"
	err = b.callMatrix(method, params, &devices)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sessionRevision != revision || b.logout != logoutIdle {
		return nil, errMatrixSessionEnded
	}
	if rpc, ok := errors.AsType[*core.HelperRPCError](err); ok && rpc.Code == matrixAuthenticationFailed {
		failure = "DEVICE_PASSWORD_REQUIRED"
		return nil, errDevicePasswordRequired
	}
	if err != nil {
		return nil, errors.New("业务权限已撤销，聊天会话尚未确认注销，请重试")
	}
	b.pendingMatrixSignOuts = slices.DeleteFunc(b.pendingMatrixSignOuts, func(id string) bool { return id == deviceID })
	return devices, nil
}
