package core

import (
	"context"
	"crypto/ed25519"
	"errors"
)

const (
	businessGetPublicKey     = "business.getPublicKey"
	businessSignRegistration = "business.signRegistrationChallenge"
	businessSign             = "business.sign"
)

type BusinessRPC interface {
	Call(ctx context.Context, method string, params, result any) error
}

type businessIdentity struct {
	MXID      string `json:"mxid"`
	DeviceID  string `json:"device_id"`
	DevicePub string `json:"device_pub"`
}

type registrationProofRequest struct {
	businessIdentity
	Audience        string `json:"aud"`
	ChallengeID     string `json:"challenge_id"`
	Nonce           string `json:"nonce"`
	ExpiresAt       uint64 `json:"expires_at"`
	OperationDigest string `json:"operation_digest"`
}

type registrationProof struct {
	MatrixSignature   string `json:"matrix_signature"`
	BusinessSignature string `json:"business_signature"`
}

type controlProofRequest struct {
	Purpose      string `json:"purpose"`
	Audience     string `json:"aud"`
	MXID         string `json:"mxid"`
	DeviceID     string `json:"device_id"`
	Method       string `json:"method"`
	PathAndQuery string `json:"path_and_query"`
	BodySHA256   string `json:"body_sha256"`
	Timestamp    int64  `json:"timestamp"`
	Nonce        string `json:"nonce"`
}

type tcpProofRequest struct {
	Purpose        string `json:"purpose"`
	Audience       string `json:"aud"`
	ResourceRef    string `json:"resource_ref"`
	ChallengeNonce string `json:"challenge_nonce"`
	PermitSHA256   string `json:"permit_sha256"`
}

func currentBusinessIdentity(ctx context.Context, rpc BusinessRPC) (businessIdentity, error) {
	var identity businessIdentity
	if err := rpc.Call(ctx, businessGetPublicKey, nil, &identity); err != nil {
		return identity, err
	}
	if _, ok := decodeS2Bytes(identity.DevicePub, ed25519.PublicKeySize); !ok || identity.MXID == "" || identity.DeviceID == "" {
		return businessIdentity{}, errors.New("invalid business identity from Matrix helper")
	}
	return identity, nil
}

func signBusiness(ctx context.Context, rpc BusinessRPC, request any) (string, error) {
	var proof struct {
		Signature string `json:"business_signature"`
	}
	if err := rpc.Call(ctx, businessSign, request, &proof); err != nil {
		return "", err
	}
	if _, ok := decodeS2Bytes(proof.Signature, ed25519.SignatureSize); !ok {
		return "", errors.New("invalid business signature from Matrix helper")
	}
	return proof.Signature, nil
}
