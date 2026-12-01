package sequences

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-ccip/deployment/deploy"
	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	cldfops "github.com/smartcontractkit/chainlink-deployments-framework/operations"
	cldflogger "github.com/smartcontractkit/chainlink-deployments-framework/pkg/logger"
	mcmstypes "github.com/smartcontractkit/mcms/types"

	mcmsbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/mcms"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	stellardeployment "github.com/smartcontractkit/chainlink-stellar/deployment"
	"github.com/smartcontractkit/chainlink-stellar/deployment/mcmsutil"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/stellardeps"
	timelockops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/timelock"
)

const governanceTestPassphrase = "Test SDF Network ; September 2015"

// governanceChain is an in-memory ledger for the MCMS and Timelock contracts:
// creation runs the constructor at the salt's predicted ID, reads serve the
// stored state through simulation, and any submitted transaction is recorded.
type governanceChain struct {
	t            *testing.T
	deployer     string
	mcmsWasm     string
	timelockWasm string
	wasmHash     map[string]xdr.Hash
	mcms         map[string]*mcmsState
	timelocks    map[string]*timelockState
	created      []string
	invoked      []string
}

type mcmsState struct {
	owner  string
	netID  [32]byte
	config mcmsbindings.Config
	label  string
}

type timelockState struct {
	minDelay uint64
	roles    map[string][]string
}

func newGovernanceChain(t *testing.T) *governanceChain {
	t.Helper()
	seed := sha256.Sum256([]byte("stellar-mcms-deploy-test"))
	kp, err := keypair.FromRawSeed(seed)
	require.NoError(t, err)
	dir := t.TempDir()
	c := &governanceChain{
		t:            t,
		deployer:     kp.Address(),
		mcmsWasm:     filepath.Join(dir, "mcms.wasm"),
		timelockWasm: filepath.Join(dir, "timelock.wasm"),
		wasmHash:     map[string]xdr.Hash{},
		mcms:         map[string]*mcmsState{},
		timelocks:    map[string]*timelockState{},
	}
	require.NoError(t, os.WriteFile(c.mcmsWasm, []byte("mcms-wasm"), 0o600))
	require.NoError(t, os.WriteFile(c.timelockWasm, []byte("timelock-wasm"), 0o600))
	return c
}

func (c *governanceChain) deps() ComponentDeps {
	return ComponentDeps{
		StellarDeps:       stellardeps.StellarDeps{Deploy: c, Invoker: c},
		NetworkPassphrase: governanceTestPassphrase,
		DeployerAddress:   c.deployer,
		Ledger:            c,
	}
}

func (c *governanceChain) wasm() governanceWasm {
	return governanceWasm{
		mcms:     func() (string, error) { return c.mcmsWasm, nil },
		timelock: func() (string, error) { return c.timelockWasm, nil },
	}
}

func (c *governanceChain) predict(salt [32]byte) string {
	id, err := stellardeployment.ComputeContractID(governanceTestPassphrase, c.deployer, salt)
	require.NoError(c.t, err)
	return id
}

func (c *governanceChain) DeployContractWithArgs(_ context.Context, wasmPath string, salt [32]byte, args []xdr.ScVal) (string, error) {
	id := c.predict(salt)
	if _, exists := c.wasmHash[id]; exists {
		return "", fmt.Errorf("contract %s already exists", id)
	}
	wasm, err := os.ReadFile(wasmPath)
	if err != nil {
		return "", err
	}
	switch wasmPath {
	case c.mcmsWasm:
		c.mcms[id], err = decodeMCMSConstructor(args)
	case c.timelockWasm:
		c.timelocks[id], err = decodeTimelockConstructor(id, args)
	default:
		err = fmt.Errorf("unknown wasm %s", wasmPath)
	}
	if err != nil {
		return "", err
	}
	c.wasmHash[id] = sha256.Sum256(wasm)
	c.created = append(c.created, id)
	return id, nil
}

func decodeMCMSConstructor(args []xdr.ScVal) (*mcmsState, error) {
	if len(args) != 7 {
		return nil, fmt.Errorf("mcms constructor takes 7 args, got %d", len(args))
	}
	owner, err := scval.AddressFromScVal(args[0])
	if err != nil {
		return nil, err
	}
	netID, err := scval.Bytes32FromScVal(args[1])
	if err != nil {
		return nil, err
	}
	addrs, err := mcmsbindings.SignerAddressesFromScVal(args[2])
	if err != nil {
		return nil, err
	}
	groups, err := mcmsbindings.SignerGroupsFromScVal(args[3])
	if err != nil {
		return nil, err
	}
	quorums, err := scval.Bytes32FromScVal(args[4])
	if err != nil {
		return nil, err
	}
	parents, err := scval.Bytes32FromScVal(args[5])
	if err != nil {
		return nil, err
	}
	label, err := scval.SymbolFromScVal(args[6])
	if err != nil {
		return nil, err
	}
	cfg := mcmsbindings.Config{GroupQuorums: quorums, GroupParents: parents}
	for i, a := range addrs.Inner {
		cfg.Signers = append(cfg.Signers, mcmsbindings.Signer{Addr: a, Group: groups.Inner[i], Index: uint32(len(cfg.Signers))})
	}
	return &mcmsState{owner: owner, netID: netID, config: cfg, label: label}, nil
}

func decodeTimelockConstructor(self string, args []xdr.ScVal) (*timelockState, error) {
	if len(args) != 4 {
		return nil, fmt.Errorf("timelock constructor takes 4 args, got %d", len(args))
	}
	delay, err := scval.Uint64FromScVal(args[0])
	if err != nil {
		return nil, err
	}
	st := &timelockState{minDelay: delay, roles: map[string][]string{timelockops.RoleAdmin: {self}}}
	for i, role := range []string{timelockops.RoleProposer, timelockops.RoleCanceller, timelockops.RoleBypasser} {
		vec, ok := args[i+1].GetVec()
		if !ok || vec == nil {
			return nil, fmt.Errorf("%s arg is not a vec", role)
		}
		for _, v := range *vec {
			a, err := scval.AddressFromScVal(v)
			if err != nil {
				return nil, err
			}
			st.roles[role] = append(st.roles[role], a)
		}
	}
	return st, nil
}

func (c *governanceChain) ContractInstanceState(_ context.Context, id string) (bool, xdr.Hash, error) {
	h, ok := c.wasmHash[id]
	return ok, h, nil
}

func (c *governanceChain) InvokeContract(_ context.Context, id, fn string, _ []xdr.ScVal) (*xdr.ScVal, error) {
	c.invoked = append(c.invoked, id+"."+fn)
	return nil, errors.New("governance test chain accepts no transactions after creation")
}

func (c *governanceChain) GetEvents(context.Context, string, uint32, []string) ([]protocolrpc.EventInfo, error) {
	return nil, nil
}

func (c *governanceChain) SimulateContract(_ context.Context, id, fn string, args []xdr.ScVal) (*xdr.ScVal, error) {
	v, err := c.read(id, fn, args)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (c *governanceChain) read(id, fn string, args []xdr.ScVal) (xdr.ScVal, error) {
	if m, ok := c.mcms[id]; ok {
		switch fn {
		case "owner":
			return scval.AddressToScVal(m.owner), nil
		case "chain_network_id":
			return scval.Bytes32ToScVal(m.netID), nil
		case "get_instance_label":
			return scval.SymbolToScVal(m.label), nil
		case "get_config":
			return m.config.ToScVal()
		}
	}
	if tl, ok := c.timelocks[id]; ok {
		switch fn {
		case "get_min_delay":
			return scval.Uint64ToScVal(tl.minDelay), nil
		case "get_role_member_count":
			role, err := scval.SymbolFromScVal(args[0])
			if err != nil {
				return xdr.ScVal{}, err
			}
			return scval.Uint32ToScVal(uint32(len(tl.roles[role]))), nil
		case "get_role_member":
			role, err := scval.SymbolFromScVal(args[0])
			if err != nil {
				return xdr.ScVal{}, err
			}
			i, err := scval.Uint32FromScVal(args[1])
			if err != nil {
				return xdr.ScVal{}, err
			}
			return scval.AddressToScVal(tl.roles[role][i]), nil
		}
	}
	return xdr.ScVal{}, fmt.Errorf("no %s on contract %s", fn, id)
}

func governanceBundle(t *testing.T) cldfops.Bundle {
	t.Helper()
	return cldfops.NewBundle(t.Context, cldflogger.Nop(), cldfops.NewMemoryReporter())
}

func signerConfig(n int) mcmstypes.Config {
	signers := make([]common.Address, n)
	for i := range signers {
		signers[i] = common.BigToAddress(big.NewInt(int64(i + 1)))
	}
	return mcmstypes.Config{Quorum: 1, Signers: signers}
}

const governanceTestSelector = 4894814558906953166

func governanceInput(refs ...datastore.AddressRef) deploy.MCMSDeploymentConfigPerChainWithAddress {
	qual := "CLLCCIP"
	return deploy.MCMSDeploymentConfigPerChainWithAddress{
		MCMSDeploymentConfigPerChain: deploy.MCMSDeploymentConfigPerChain{
			Proposer:         signerConfig(3),
			Canceller:        signerConfig(2),
			Bypasser:         signerConfig(1),
			TimelockMinDelay: big.NewInt(3600),
			Qualifier:        &qual,
		},
		ChainSelector:     governanceTestSelector,
		ExistingAddresses: refs,
	}
}

// predictedGovernance returns the four IDs the deployer's salts predict, in
// AllMCMSRoles order followed by the Timelock.
func (c *governanceChain) predictedGovernance(in deploy.MCMSDeploymentConfigPerChainWithAddress) []string {
	qual, label := mcmsutil.QualifierStr(in.Qualifier), mcmsutil.QualifierStr(in.Label)
	ids := make([]string, 0, 4)
	for _, role := range mcmsutil.AllMCMSRoles {
		ids = append(ids, c.predict(mcmsutil.MCMSRoleDeploySalt(in.ChainSelector, qual, label, role)))
	}
	return append(ids, c.predict(mcmsutil.TimelockDeploySalt(in.ChainSelector, qual, label)))
}

func outputAddresses(refs []datastore.AddressRef) []string {
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r.Address
	}
	return out
}

func sorted(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}

func TestDeployStellarMCMS_CreatesEachContractAtItsPredictedAddress(t *testing.T) {
	t.Parallel()
	// #given an empty ledger and no refs
	c := newGovernanceChain(t)
	in := governanceInput()

	// #when the MCMS stack deploys
	out, err := deployStellarMCMS(governanceBundle(t), c.deps(), in, c.wasm())

	// #then all four contracts land at their predicted IDs, wired to each other, with no other transaction
	require.NoError(t, err)
	want := c.predictedGovernance(in)
	require.Equal(t, sorted(want), sorted(c.created))
	require.Equal(t, want, outputAddresses(out.Addresses))
	tl := want[3]
	for _, id := range want[:3] {
		require.Equal(t, tl, c.mcms[id].owner)
	}
	require.Equal(t, map[string][]string{
		timelockops.RoleAdmin:     {tl},
		timelockops.RoleProposer:  {want[0]},
		timelockops.RoleCanceller: {want[0], want[1]},
		timelockops.RoleBypasser:  {want[2]},
	}, c.timelocks[tl].roles)
	require.Empty(t, c.invoked)
}

func TestDeployStellarMCMS_RerunWithLiveRefsSendsNoTransaction(t *testing.T) {
	t.Parallel()
	// #given a completed deploy whose refs are all live
	c := newGovernanceChain(t)
	first, err := deployStellarMCMS(governanceBundle(t), c.deps(), governanceInput(), c.wasm())
	require.NoError(t, err)
	created := len(c.created)

	// #when it reruns with those refs and no cached reports
	out, err := deployStellarMCMS(governanceBundle(t), c.deps(), governanceInput(first.Addresses...), c.wasm())

	// #then it returns the same refs without creating or invoking anything
	require.NoError(t, err)
	require.Equal(t, first.Addresses, out.Addresses)
	require.Len(t, c.created, created)
	require.Empty(t, c.invoked)
}

func TestDeployStellarMCMS_RefWithoutLiveInstanceFails(t *testing.T) {
	t.Parallel()
	for i, name := range []string{"proposer", "canceller", "bypasser", "timelock"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// #given refs for all four contracts where this one has no instance on chain
			c := newGovernanceChain(t)
			first, err := deployStellarMCMS(governanceBundle(t), c.deps(), governanceInput(), c.wasm())
			require.NoError(t, err)
			missing := first.Addresses[i].Address
			delete(c.wasmHash, missing)
			created := len(c.created)

			// #when the deploy reruns with those refs
			_, err = deployStellarMCMS(governanceBundle(t), c.deps(), governanceInput(first.Addresses...), c.wasm())

			// #then it names the missing address and creates nothing
			require.ErrorContains(t, err, missing)
			require.ErrorContains(t, err, "no live contract instance")
			require.Len(t, c.created, created)
		})
	}
}

func TestDeployStellarMCMS_AdoptsConstructedContractsAfterACrash(t *testing.T) {
	t.Parallel()
	// #given a run that created all four contracts but lost its refs and reports
	c := newGovernanceChain(t)
	first, err := deployStellarMCMS(governanceBundle(t), c.deps(), governanceInput(), c.wasm())
	require.NoError(t, err)
	created := len(c.created)

	// #when the deploy reruns with no refs and a fresh reporter
	out, err := deployStellarMCMS(governanceBundle(t), c.deps(), governanceInput(), c.wasm())

	// #then it adopts every contract after reading it back, creating nothing new
	require.NoError(t, err)
	require.Equal(t, first.Addresses, out.Addresses)
	require.Len(t, c.created, created)
	require.Empty(t, c.invoked)
}

func TestDeployStellarMCMS_AdoptionRejectsDriftedConstructorState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		drift func(c *governanceChain, ids []string)
		want  string
	}{
		{"mcms owner", func(c *governanceChain, ids []string) { c.mcms[ids[0]].owner = c.deployer }, "owner is"},
		{"mcms signers", func(c *governanceChain, ids []string) { c.mcms[ids[1]].config.Signers[0].Group = 1 }, "signer 0"},
		{"mcms label", func(c *governanceChain, ids []string) { c.mcms[ids[2]].label = "PROPOSER" }, "instance label"},
		{"timelock proposers", func(c *governanceChain, ids []string) {
			c.timelocks[ids[3]].roles[timelockops.RoleProposer] = append(c.timelocks[ids[3]].roles[timelockops.RoleProposer], c.deployer)
		}, "PROPOSER members"},
		{"timelock admin", func(c *governanceChain, ids []string) {
			c.timelocks[ids[3]].roles[timelockops.RoleAdmin] = append(c.timelocks[ids[3]].roles[timelockops.RoleAdmin], c.deployer)
		}, "ADMIN members"},
		{"timelock delay", func(c *governanceChain, ids []string) { c.timelocks[ids[3]].minDelay = 1 }, "min delay"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// #given constructed contracts with no refs whose state no longer matches the input
			c := newGovernanceChain(t)
			in := governanceInput()
			_, err := deployStellarMCMS(governanceBundle(t), c.deps(), in, c.wasm())
			require.NoError(t, err)
			tc.drift(c, c.predictedGovernance(in))

			// #when the deploy tries to adopt them
			_, err = deployStellarMCMS(governanceBundle(t), c.deps(), in, c.wasm())

			// #then the readback rejects the drifted field
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestDeployStellarMCMS_CreatesTheMaximumSignerConfig(t *testing.T) {
	t.Parallel()
	// #given a proposer config with the contract's 200-signer maximum
	c := newGovernanceChain(t)
	in := governanceInput()
	in.Proposer = signerConfig(200)

	// #when the MCMS stack deploys
	_, err := deployStellarMCMS(governanceBundle(t), c.deps(), in, c.wasm())

	// #then the proposer MCMS holds all 200 signers in ascending order
	require.NoError(t, err)
	signers := c.mcms[c.predictedGovernance(in)[0]].config.Signers
	require.Len(t, signers, 200)
	for i := 1; i < len(signers); i++ {
		require.Less(t, string(signers[i-1].Addr[:]), string(signers[i].Addr[:]))
	}
}

func TestDeployStellarMCMS_InvalidSignerConfigCreatesNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		cfg  mcmstypes.Config
	}{
		{"quorum above signer count", mcmstypes.Config{Quorum: 2, Signers: signerConfig(1).Signers}},
		{"zero quorum", mcmstypes.Config{Quorum: 0, Signers: signerConfig(1).Signers}},
		{"no signers", mcmstypes.Config{Quorum: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// #given a canceller config the MCMS contract would reject
			c := newGovernanceChain(t)
			in := governanceInput()
			in.Canceller = tc.cfg

			// #when the MCMS stack deploys
			_, err := deployStellarMCMS(governanceBundle(t), c.deps(), in, c.wasm())

			// #then it fails before creating any contract
			require.ErrorContains(t, err, "canceller")
			require.Empty(t, c.created)
		})
	}
}
