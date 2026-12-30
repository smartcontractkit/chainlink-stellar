package contracttransmitter

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	tarbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/token_admin_registry"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/smartcontractkit/chainlink-stellar/relayer/mocks"
)

func TestCLLTokenPoolsPagination(t *testing.T) {
	m := mocks.NewMockInvoker(t)
	registry := contractStrkey(t, 0xF0)
	owner := contractStrkey(t, 0xF1)
	externalAdmin := contractStrkey(t, 0xF2)
	externalPool := contractStrkey(t, 0xF3)
	cllPool := contractStrkey(t, 0xF4)

	firstPage := make([]string, tokenPoolPageSize)
	for i := range firstPage {
		firstPage[i] = contractStrkey(t, byte(i+1))
	}
	lastToken := contractStrkey(t, byte(len(firstPage)+1))

	expectRegistryOwner(m, registry, owner).Once()
	expectRegistryPage(m, registry, 0, firstPage).Once()
	expectRegistryPage(m, registry, tokenPoolPageSize, []string{lastToken}).Once()
	for _, token := range firstPage {
		expectRegistryTokenConfig(t, m, registry, token, tarbindings.TokenConfig{
			Administrator: &externalAdmin,
			TokenPool:     &externalPool,
		}).Once()
	}
	expectRegistryTokenConfig(t, m, registry, lastToken, tarbindings.TokenConfig{
		Administrator: &owner,
		TokenPool:     &cllPool,
	}).Once()

	trust := &restoreTrust{invoker: m}
	pools, err := trust.cllTokenPools(context.Background(), registry)
	require.NoError(t, err)
	assert.Equal(t, []string{cllPool}, pools)
}

func TestRestoreTrustTokenPoolRefresh(t *testing.T) {
	m := mocks.NewMockInvoker(t)
	registry := contractStrkey(t, 0xF0)
	owner := contractStrkey(t, 0xF1)
	firstToken, secondToken := contractStrkey(t, 0x30), contractStrkey(t, 0x31)
	firstPool, secondPool := contractStrkey(t, 0x40), contractStrkey(t, 0x41)
	now := time.Now()

	trust := &restoreTrust{
		invoker:            m,
		static:             []string{},
		tokenAdminRegistry: registry,
		lanes:              map[uint64]trustSnapshot{2: {fetchedAt: now}},
		now:                func() time.Time { return now },
	}

	expectRegistryOwner(m, registry, owner).Twice()
	expectRegistryPage(m, registry, 0, []string{firstToken}).Once()
	expectRegistryTokenConfig(t, m, registry, firstToken, tarbindings.TokenConfig{
		Administrator: &owner,
		TokenPool:     &firstPool,
	}).Once()
	expectRegistryPage(m, registry, 0, []string{secondToken}).Once()
	expectRegistryTokenConfig(t, m, registry, secondToken, tarbindings.TokenConfig{
		Administrator: &owner,
		TokenPool:     &secondPool,
	}).Once()

	contracts, err := trust.contracts(context.Background(), 2)
	require.NoError(t, err)
	assert.Equal(t, []string{firstPool}, contracts)

	// The cached snapshot is reused before the TTL expires.
	contracts, err = trust.contracts(context.Background(), 2)
	require.NoError(t, err)
	assert.Equal(t, []string{firstPool}, contracts)

	now = now.Add(tokenPoolTrustTTL)
	// Keep the unrelated lane snapshot fresh to isolate the registry refresh.
	trust.lanes[2] = trustSnapshot{fetchedAt: now}
	contracts, err = trust.contracts(context.Background(), 2)
	require.NoError(t, err)
	assert.Equal(t, []string{secondPool}, contracts)
}

func TestCLLTokenPoolsRegistryFailures(t *testing.T) {
	t.Run("missing registry owner", func(t *testing.T) {
		m := mocks.NewMockInvoker(t)
		registry := contractStrkey(t, 0xF0)
		value := scval.OptionalAddressToScVal(nil)
		m.On("SimulateContract", mock.Anything, registry, "owner", mock.Anything).Return(&value, nil).Once()

		trust := &restoreTrust{invoker: m}
		_, err := trust.cllTokenPools(context.Background(), registry)
		require.ErrorContains(t, err, "has no owner")
	})

	t.Run("token enumeration", func(t *testing.T) {
		m := mocks.NewMockInvoker(t)
		registry := contractStrkey(t, 0xF0)
		expectRegistryOwner(m, registry, contractStrkey(t, 0xF1)).Once()
		m.On("SimulateContract", mock.Anything, registry, "get_all_configured_tokens", mock.Anything).
			Return((*xdr.ScVal)(nil), errors.New("rpc down")).Once()

		trust := &restoreTrust{invoker: m}
		_, err := trust.cllTokenPools(context.Background(), registry)
		require.ErrorContains(t, err, "read configured tokens")
	})

	t.Run("token config", func(t *testing.T) {
		m := mocks.NewMockInvoker(t)
		registry := contractStrkey(t, 0xF0)
		token := contractStrkey(t, 0x30)
		expectRegistryOwner(m, registry, contractStrkey(t, 0xF1)).Once()
		expectRegistryPage(m, registry, 0, []string{token}).Once()
		m.On("SimulateContract", mock.Anything, registry, "get_token_config", mock.Anything).
			Return((*xdr.ScVal)(nil), errors.New("rpc down")).Once()

		trust := &restoreTrust{invoker: m}
		_, err := trust.cllTokenPools(context.Background(), registry)
		require.ErrorContains(t, err, "read token "+token+" config")
	})
}
