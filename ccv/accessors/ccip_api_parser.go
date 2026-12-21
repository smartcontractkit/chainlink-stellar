package accessors

import (
	"github.com/smartcontractkit/chainlink-ccv/pkg/chainaccess"
	"github.com/smartcontractkit/chainlink-ccv/protocol"

	"github.com/smartcontractkit/chainlink-stellar/ccv/common"
)

var _ chainaccess.CCIPAPIParser = (*accessor)(nil)

// CCIPAPIParser implements chainaccess.Accessor: the accessor itself parses
// CCIP API address strings (EVM pattern — parsing needs no chain state).
func (a *accessor) CCIPAPIParser() (chainaccess.CCIPAPIParser, error) {
	return a, nil
}

// DecodeAddress implements chainaccess.CCIPAPIParser: it parses a CCIP API
// fee-token address (C… strkey, or 0x-hex as the deployment datastore keys
// Stellar tokens) into the same 32 bytes FQState price keys use, so pricer
// workload stats line up with FeeQuoter prices.
func (a *accessor) DecodeAddress(address string) (protocol.UnknownAddress, error) {
	raw, err := common.DecodeContractID(address)
	if err != nil {
		return nil, err
	}
	return protocol.UnknownAddress(raw), nil
}
