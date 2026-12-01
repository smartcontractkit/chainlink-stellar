//go:build integration

package integration

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	chainsel "github.com/smartcontractkit/chain-selectors"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/require"

	mcmsbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/mcms"
	timelockbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/timelock"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	helpers "github.com/smartcontractkit/chainlink-stellar/tests/testutils"
)

// CI builds the same bytes as the CRE artifact, so an appended Wasm custom
// section gives the upgrade target a new hash with the same code.
func uploadCREArtifact(ctx context.Context, t *testing.T, projectRoot string, upload func(context.Context, []byte) (xdr.Hash, error), name string) xdr.Hash {
	t.Helper()
	wasm, err := os.ReadFile(filepath.Join(projectRoot, "deployment", "cre", "artifacts", name))
	require.NoError(t, err)
	wasm = append(wasm, 0x00, 0x08, 0x07, 'u', 'p', 'g', 'r', 'a', 'd', 'e')
	hash, err := upload(ctx, wasm)
	require.NoError(t, err)
	return hash
}

func TestGovernanceTimelockUpgradeKeepsConstructorState(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	projectRoot, deployerKP, deployer, _, _, _ := GetIsolatedTestEnv(ctx, t)
	pk, err := crypto.HexToECDSA(helpers.Anvil0SKHex)
	require.NoError(t, err)
	chainNetID, err := helpers.ChainNetworkIDFromHex(chainsel.STELLAR_LOCALNET.ChainID)
	require.NoError(t, err)

	var quorums, parents [32]byte
	quorums[0] = 1
	signers := mcmsbindings.SignerAddresses{Inner: [][32]byte{helpers.PaddedEthAddress(&pk.PublicKey)}}
	groups := mcmsbindings.SignerGroups{Inner: []uint32{0}}
	mcmsID := deployConstructed(ctx, t, projectRoot, deployer, deployerKP.Address(), "mcms.wasm", "gov-upgrade-mcms",
		mustCtor(t)(mcmsbindings.ConstructorArgs(deployerKP.Address(), chainNetID, signers, groups, quorums, parents, "PROPOSER")))
	timelockID := deployConstructed(ctx, t, projectRoot, deployer, deployerKP.Address(), "timelock.wasm", "gov-upgrade-timelock",
		mustCtor(t)(timelockbindings.ConstructorArgs(0, []string{deployerKP.Address()}, []string{mcmsID}, []string{})))
	requireNoInitializeExport(ctx, t, deployer, mcmsID)
	requireNoInitializeExport(ctx, t, deployer, timelockID)

	t.Run("mcms", func(t *testing.T) {
		mcmsClient := mcmsbindings.NewMcmsClient(deployer, mcmsID)
		cfgBefore, err := mcmsClient.GetConfig(ctx)
		require.NoError(t, err)
		_, oldHash, err := deployer.ContractInstanceState(ctx, mcmsID)
		require.NoError(t, err)
		newHash := uploadCREArtifact(ctx, t, projectRoot, deployer.UploadContractWASMBytes, "mcms.wasm")
		require.NotEqual(t, oldHash, newHash, "upgrade target must be a different executable")

		require.NoError(t, mcmsClient.Upgrade(ctx, newHash))

		_, gotHash, err := deployer.ContractInstanceState(ctx, mcmsID)
		require.NoError(t, err)
		require.Equal(t, newHash, gotHash)
		owner, err := mcmsClient.Owner(ctx)
		require.NoError(t, err)
		require.Equal(t, deployerKP.Address(), *owner)
		cfgAfter, err := mcmsClient.GetConfig(ctx)
		require.NoError(t, err)
		require.Equal(t, cfgBefore, cfgAfter)
		// A rerun constructor would apply the config again and bump the version past 1.
		version, err := mcmsClient.GetConfigVersion(ctx)
		require.NoError(t, err)
		require.Equal(t, uint64(1), version)
		label, err := mcmsClient.GetInstanceLabel(ctx)
		require.NoError(t, err)
		require.Equal(t, "PROPOSER", label)
		netVal, err := deployer.SimulateContract(ctx, mcmsID, "chain_network_id", nil)
		require.NoError(t, err)
		netID, err := scval.Bytes32FromScVal(*netVal)
		require.NoError(t, err)
		require.Equal(t, chainNetID, netID)
	})

	t.Run("timelock", func(t *testing.T) {
		tl := timelockbindings.NewTimelockClient(deployer, timelockID)
		_, oldHash, err := deployer.ContractInstanceState(ctx, timelockID)
		require.NoError(t, err)
		newHash := uploadCREArtifact(ctx, t, projectRoot, deployer.UploadContractWASMBytes, "timelock.wasm")
		require.NotEqual(t, oldHash, newHash, "upgrade target must be a different executable")

		// ADMIN is the timelock alone, so the upgrade is a scheduled self-call.
		upgradeArgs, err := helpers.EncodeTimelockCallArgs([]xdr.ScVal{scval.AddressToScVal(timelockID), scval.Bytes32ToScVal(newHash)})
		require.NoError(t, err)
		calls := singleCallBatch(timelockbindings.Call{Target: timelockID, Function: "upgrade", ArgsXdr: upgradeArgs})
		var predecessor [32]byte
		salt := randSalt(t)
		require.NoError(t, tl.ScheduleBatch(ctx, deployerKP.Address(), calls, predecessor, salt, 0))
		require.NoError(t, tl.ExecuteBatch(ctx, calls, predecessor, salt))

		_, gotHash, err := deployer.ContractInstanceState(ctx, timelockID)
		require.NoError(t, err)
		require.Equal(t, newHash, gotHash)
		delay, err := tl.GetMinDelay(ctx)
		require.NoError(t, err)
		require.Equal(t, uint64(0), delay)
		for role, want := range map[string][]string{
			"ADMIN":     {timelockID},
			"PROPOSER":  {deployerKP.Address()},
			"CANCELLER": {mcmsID},
			"BYPASSER":  {},
		} {
			n, err := tl.GetRoleMemberCount(ctx, role)
			require.NoError(t, err)
			got := make([]string, 0, n)
			for i := range n {
				m, err := tl.GetRoleMember(ctx, role, i)
				require.NoError(t, err)
				got = append(got, m)
			}
			require.Equal(t, want, got, role)
		}
	})
}
