package testing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"go.sia.tech/core/types"
	sdk "go.sia.tech/siastorage"

	"go.lumeweb.com/portal/service"
	"go.lumeweb.com/portal/service/internal/indexd"
)

// This file provides hand-written mocks for the indexd.SDK, indexd.PackedUploader,
// and indexd.StagingBackend interfaces. They are hand-written (not mockery-generated)
// because the interfaces live in the internal package service/internal/indexd,
// which mockery cannot reach from outside the service module.
//
// Tests in core/internal/service_tests/ import these mocks to test the public
// service.RenterService API without a real Sia network.

// --- Re-exported interface types ---
// These type aliases let external test packages satisfy the internal interfaces.

// RenterSDK is the indexd.SDK interface re-exported for testing.
type RenterSDK = indexd.SDK

// RenterPackedUploader is the indexd.PackedUploader interface re-exported for testing.
type RenterPackedUploader = indexd.PackedUploader

// RenterStagingBackend is the indexd.StagingBackend interface re-exported for testing.
type RenterStagingBackend = indexd.StagingBackend

// --- Mock implementations ---

// errSealCallFailure lets a test fail one re-seal without making every SealObject call fail the
// way SealErr does.
var errSealCallFailure = errors.New("mock seal failure")

// MockRenterSDK is a mock indexd.SDK for renter service tests.
type MockRenterSDK struct {
	Upload             *MockRenterPackedUpload
	UploadErr          error
	UploadOpts         []sdk.UploadOption
	UploadFactory      func() *MockRenterPackedUpload // if set, UploadPacked calls this to create a fresh upload
	PinErr             error
	DeleteErr          error
	PinnedObjs         []*sdk.Object
	DeletedObjs        []types.Hash256
	DownloadData       []byte
	DownloadErr        error
	DownloadOpts       []sdk.DownloadOption
	UnsealObj          *sdk.Object
	UnsealErr          error
	SealObj            sdk.SealedObject
	SealErr            error
	SealCalls          int   // number of SealObject calls (records loop re-seals)
	SealFailOnCalls    []int // returns errSealCallFailure on these 1-indexed calls
	ObjectEventsResult []sdk.ObjectEvent
	ObjectEventsErr    error

	CreateSpaceCalls    int
	LastSpaceName       string
	LastSpaceMetadata   []byte
	CreateSpaceErr      error
	CreatedPublicKey    [32]byte // returned as the space public key
	CreatedSeed         [32]byte // returned as the space key seed
	CreateSpaceHook     func(name string, metadata []byte) // called on each CreateSpace (for race simulation)
	SharedSpaceErr      error
	SharedSpaceSeeds    [][32]byte // seeds SharedSpace was called with
	SpaceHandle         *MockSpaceHandle // returned by SharedSpace; lazily created when nil
	// SpaceHandlesBySeed, when set, returns the handle mapped to the requested
	// seed (per-space fixtures for sync-loop tests). Falls back to SpaceHandle.
	SpaceHandlesBySeed map[[32]byte]indexd.SpaceHandle
}

func (m *MockRenterSDK) CreateSpace(_ context.Context, name string, metadata []byte) ([32]byte, [32]byte, error) {
	m.CreateSpaceCalls++
	m.LastSpaceName = name
	m.LastSpaceMetadata = metadata
	if m.CreateSpaceHook != nil {
		m.CreateSpaceHook(name, metadata)
	}
	if m.CreateSpaceErr != nil {
		return [32]byte{}, [32]byte{}, m.CreateSpaceErr
	}
	return m.CreatedPublicKey, m.CreatedSeed, nil
}

func (m *MockRenterSDK) SharedSpace(_ context.Context, seed [32]byte) (indexd.SpaceHandle, error) {
	m.SharedSpaceSeeds = append(m.SharedSpaceSeeds, seed)
	if m.SharedSpaceErr != nil {
		return nil, m.SharedSpaceErr
	}
	if h, ok := m.SpaceHandlesBySeed[seed]; ok {
		return h, nil
	}
	if m.SpaceHandle == nil {
		m.SpaceHandle = &MockSpaceHandle{}
	}
	return m.SpaceHandle, nil
}

func (m *MockRenterSDK) UploadPacked(_ context.Context, opts ...sdk.UploadOption) (indexd.PackedUploader, error) {
	m.UploadOpts = opts
	if m.UploadErr != nil {
		return nil, m.UploadErr
	}
	if m.UploadFactory != nil {
		return m.UploadFactory(), nil
	}
	return m.Upload, nil
}

func (m *MockRenterSDK) Download(_ context.Context, obj *sdk.Object, opts ...sdk.DownloadOption) (io.ReadCloser, error) {
	m.DownloadOpts = opts
	if m.DownloadErr != nil {
		return nil, m.DownloadErr
	}
	return io.NopCloser(bytes.NewReader(m.DownloadData)), nil
}

func (m *MockRenterSDK) PinObject(_ context.Context, obj *sdk.Object) error {
	m.PinnedObjs = append(m.PinnedObjs, obj)
	return m.PinErr
}

func (m *MockRenterSDK) DeleteObject(_ context.Context, key [32]byte) error {
	m.DeletedObjs = append(m.DeletedObjs, key)
	return m.DeleteErr
}

func (m *MockRenterSDK) SealObject(_ *sdk.Object) (sdk.SealedObject, error) {
	m.SealCalls++
	for _, call := range m.SealFailOnCalls {
		if call == m.SealCalls {
			return sdk.SealedObject{}, errSealCallFailure
		}
	}
	return m.SealObj, m.SealErr
}

func (m *MockRenterSDK) UnsealObject(_ sdk.SealedObject) (*sdk.Object, error) {
	return m.UnsealObj, m.UnsealErr
}

func (m *MockRenterSDK) ObjectEvents(_ context.Context, _ sdk.EventCursor, _ int) ([]sdk.ObjectEvent, error) {
	return m.ObjectEventsResult, m.ObjectEventsErr
}

// MockRenterPackedUpload is a mock indexd.PackedUploader.
type MockRenterPackedUpload struct {
	AddedData      [][]byte
	AddErr         error
	AddFailOnCalls []int // Add returns AddErr on these call numbers (1-indexed)
	FinalizeErr    error
	FinalizeObjs   []*sdk.Object
	Objects        []*sdk.Object
	Closed         bool
	AddCallCount   int
	FinalizeCount  int
	AddFailOnCall  int // if >0, Add returns AddErr on this call number (1-indexed)
}

func (m *MockRenterPackedUpload) Add(_ context.Context, r io.Reader) (int64, error) {
	if m.Closed {
		return 0, errors.New("upload closed")
	}
	m.AddCallCount++
	// Check single-call failure
	if m.AddFailOnCall > 0 && m.AddCallCount == m.AddFailOnCall {
		return 0, m.AddErr
	}
	// Check multi-call failures
	for _, failCall := range m.AddFailOnCalls {
		if m.AddCallCount == failCall {
			return 0, m.AddErr
		}
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}
	m.AddedData = append(m.AddedData, data)
	return int64(len(data)), nil
}

func (m *MockRenterPackedUpload) Finalize(_ context.Context) ([]*sdk.Object, error) {
	m.FinalizeCount++
	if m.FinalizeErr != nil {
		return nil, m.FinalizeErr
	}
	if m.FinalizeObjs != nil {
		return m.FinalizeObjs, nil
	}
	if m.Objects != nil {
		return m.Objects, nil
	}
	// Return one mock object per added chunk.
	n := len(m.AddedData)
	objs := make([]*sdk.Object, n)
	for i := range objs {
		objs[i] = sdk.NewEmptyObject()
	}
	return objs, nil
}

func (m *MockRenterPackedUpload) Close() error {
	m.Closed = true
	return nil
}

// MockSpaceHandle is a hand-written mock of indexd.SpaceHandle for space
// destination tests. It mirrors the MockRenterSDK conventions: recorded calls,
// injectable errors, and canned results.
type MockSpaceHandle struct {
	Upload       *MockRenterPackedUpload // packed upload into the space; lazily created when nil
	UploadErr    error
	UploadOpts   []sdk.UploadOption
	PinErr       error
	PinnedObjs   []*sdk.Object
	DeletedIDs   []types.Hash256
	DeleteErr    error
	Objects      map[types.Hash256]*sdk.Object // returned by Object(id)
	ObjectErr    error
	DownloadData []byte
	DownloadErr  error
	EventsResult []sdk.ObjectEvent
	EventsErr    error
	// EventsFixture, when set, drives cursor paging like the fork: a zero cursor pages from the start
	// and a non-zero one resumes after the event it names; an unknown cursor is an error. The legacy
	// EventsResult/EventsErr path is unchanged for existing tests.
	EventsFixture     []sdk.ObjectEvent
	EventsErrOnCall   int             // return EventsErr on this 1-indexed call, others served
	EventsCalls       int             // total ObjectEvents calls
	EventsFirstCursor sdk.EventCursor // cursor passed on the first call
	EventsCursor      sdk.EventCursor // last cursor passed to ObjectEvents
	EventsLimit       int
}

func (m *MockSpaceHandle) UploadPacked(_ context.Context, opts ...sdk.UploadOption) (indexd.PackedUploader, error) {
	m.UploadOpts = opts
	if m.UploadErr != nil {
		return nil, m.UploadErr
	}
	if m.Upload == nil {
		m.Upload = &MockRenterPackedUpload{}
	}
	return m.Upload, nil
}

func (m *MockSpaceHandle) PinObject(_ context.Context, obj *sdk.Object) error {
	m.PinnedObjs = append(m.PinnedObjs, obj)
	if m.Objects != nil && m.Objects[obj.ID()] == nil {
		m.Objects[obj.ID()] = obj
	}
	return m.PinErr
}

func (m *MockSpaceHandle) Download(_ context.Context, _ *sdk.Object, _ ...sdk.DownloadOption) (io.ReadCloser, error) {
	if m.DownloadErr != nil {
		return nil, m.DownloadErr
	}
	return io.NopCloser(bytes.NewReader(m.DownloadData)), nil
}

func (m *MockSpaceHandle) Object(_ context.Context, id types.Hash256) (*sdk.Object, error) {
	if m.ObjectErr != nil {
		return nil, m.ObjectErr
	}
	obj, ok := m.Objects[id]
	if !ok {
		return nil, fmt.Errorf("object %s not found in space", id)
	}
	return obj, nil
}

func (m *MockSpaceHandle) DeleteObject(_ context.Context, id types.Hash256) error {
	m.DeletedIDs = append(m.DeletedIDs, id)
	delete(m.Objects, id)
	return m.DeleteErr
}

func (m *MockSpaceHandle) ObjectEvents(_ context.Context, after sdk.EventCursor, limit int) ([]sdk.ObjectEvent, error) {
	m.EventsCalls++
	if m.EventsCalls == 1 {
		m.EventsFirstCursor = after
	}
	m.EventsCursor = after
	m.EventsLimit = limit
	// EventsErrOnCall takes precedence: it fails one call and leaves the rest served.
	if m.EventsErrOnCall > 0 {
		if m.EventsCalls == m.EventsErrOnCall {
			return nil, m.EventsErr
		}
	} else if m.EventsErr != nil {
		return nil, m.EventsErr
	}
	if m.EventsFixture != nil {
		start := 0
		if !after.IsZero() {
			found := -1
			for i, ev := range m.EventsFixture {
				if ev.ID == after.AfterID && ev.UpdatedAt.Equal(after.After) {
					found = i
					break
				}
			}
			if found < 0 {
				return nil, fmt.Errorf("event cursor does not match any fixture event")
			}
			start = found + 1
		}
		end := len(m.EventsFixture)
		if limit > 0 && start+limit < end {
			end = start + limit
		}
		return m.EventsFixture[start:end], nil
	}
	return m.EventsResult, m.EventsErr
}

// MockStagingBackend is an in-memory indexd.StagingBackend for tests.
type MockStagingBackend struct {
	Data      map[string][]byte
	NextID    int
	PutErr    error
	GetErr    error // if set, Get always returns this error
	DeleteErr error
}

func NewMockStagingBackend() *MockStagingBackend {
	return &MockStagingBackend{Data: make(map[string][]byte)}
}

func (m *MockStagingBackend) Put(_ context.Context, reader io.Reader) (string, error) {
	if m.PutErr != nil {
		return "", m.PutErr
	}
	buf, err := io.ReadAll(reader)
	if err != nil {
		return "", err
	}
	key := fmt.Sprintf("staging/%d", m.NextID)
	m.NextID++
	m.Data[key] = buf
	return key, nil
}

func (m *MockStagingBackend) Get(_ context.Context, stagingKey string, offset, length int64) (io.ReadCloser, error) {
	if m.GetErr != nil {
		return nil, m.GetErr
	}
	data, ok := m.Data[stagingKey]
	if !ok {
		return nil, fmt.Errorf("staging key not found: %s", stagingKey)
	}
	if offset > 0 {
		if int64(len(data)) < offset {
			return nil, fmt.Errorf("offset out of range")
		}
		data = data[offset:]
	}
	if length >= 0 && int64(len(data)) > length {
		data = data[:length]
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (m *MockStagingBackend) Delete(_ context.Context, stagingKey string) error {
	if m.DeleteErr != nil {
		return m.DeleteErr
	}
	delete(m.Data, stagingKey)
	return nil
}

func (m *MockStagingBackend) Size(_ context.Context, stagingKey string) (int64, error) {
	data, ok := m.Data[stagingKey]
	if !ok {
		return 0, fmt.Errorf("staging key not found: %s", stagingKey)
	}
	return int64(len(data)), nil
}

// --- Test helpers ---

// SetupRenterService creates a RenterService wired with mock SDK and staging backend,
// registered in the test context. Returns the service, mock SDK, and mock staging backend.
func SetupRenterService(slabSize int64) (*service.RenterService, *MockRenterSDK, *MockStagingBackend) {
	mockSDK := &MockRenterSDK{
		Upload: &MockRenterPackedUpload{},
	}
	mockStaging := NewMockStagingBackend()
	renter := &service.RenterService{}
	renter.SetSDK(mockSDK)
	renter.SetStagingBackend(mockStaging)
	renter.SetSlabSize(slabSize)
	return renter, mockSDK, mockStaging
}
