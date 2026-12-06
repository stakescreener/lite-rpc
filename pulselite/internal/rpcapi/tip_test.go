package rpcapi

import (
	"context"
	"crypto/ecdsa"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/pulsechainlite/pulselite/internal/chain"
	"github.com/pulsechainlite/pulselite/internal/exec"
	"github.com/pulsechainlite/pulselite/internal/testutil"
)

// buildTipChain builds 20 blocks on chainID. Each key sender holds plenty of
// funds. fill adds a block's transactions: send sends one from key to to with
// tip.
func buildTipChain(t *testing.T, chainID int64, keys int, fill func(b *core.BlockGen, keys []*ecdsa.PrivateKey, send func(key *ecdsa.PrivateKey, to common.Address, tip *big.Int))) *EthAPI {
	t.Helper()
	cfg := testutil.Config()
	cfg.ChainID = big.NewInt(chainID)
	funds := new(big.Int).Mul(big.NewInt(1e9), big.NewInt(params.Ether))
	alloc := types.GenesisAlloc{}
	ks := make([]*ecdsa.PrivateKey, keys)
	for i := range ks {
		ks[i], _ = crypto.GenerateKey()
		alloc[crypto.PubkeyToAddress(ks[i].PublicKey)] = types.Account{Balance: funds}
	}
	genesis := &core.Genesis{
		Config:     cfg,
		Difficulty: common.Big0,
		Alloc:      alloc,
		BaseFee:    big.NewInt(params.InitialBaseFee),
		GasLimit:   30_000_000,
	}
	signer := types.LatestSigner(cfg)
	_, blocks, _ := core.GenerateChainWithGenesis(genesis, beacon.New(ethash.NewFaker()), 20, func(i int, b *core.BlockGen) {
		send := func(key *ecdsa.PrivateKey, to common.Address, tip *big.Int) {
			from := crypto.PubkeyToAddress(key.PublicKey)
			tx, err := types.SignNewTx(key, signer, &types.DynamicFeeTx{
				ChainID: cfg.ChainID, Nonce: b.TxNonce(from), GasTipCap: tip,
				GasFeeCap: new(big.Int).Add(new(big.Int).Mul(b.BaseFee(), big.NewInt(2)), tip), Gas: 21000, To: &to,
			})
			if err != nil {
				t.Fatal(err)
			}
			b.AddTx(tx)
		}
		fill(b, ks, send)
	})
	ch, err := chain.Open("", cfg, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	ch.AddHeader(genesis.ToBlock().Header())
	for _, b := range blocks {
		ch.AddBlock(b)
	}
	if _, err := ch.SetHead(blocks[len(blocks)-1].Hash()); err != nil {
		t.Fatal(err)
	}
	return NewEthAPI(&Backend{Chain: ch, Exec: exec.New(cfg, nil, ch, 40)})
}

// gethTips makes 369 use geth's oracle until the test ends, for tests whose
// blocks tip a few gwei, which erigon's oracle skips.
func gethTips(t *testing.T) {
	saved := tipOracles
	tipOracles = nil
	t.Cleanup(func() { tipOracles = saved })
}

// tipChain builds 20 blocks on 943, which uses geth's oracle. In each block,
// low sends three transactions with tip lowTip and market sends three with a
// 1 gwei tip. If lowIsCoinbase, low is also the coinbase of every block.
func tipChain(t *testing.T, lowTip int64, lowIsCoinbase bool) *EthAPI {
	t.Helper()
	to := common.HexToAddress("0x1234")
	return buildTipChain(t, 943, 2, func(b *core.BlockGen, keys []*ecdsa.PrivateKey, send func(*ecdsa.PrivateKey, common.Address, *big.Int)) {
		if lowIsCoinbase {
			b.SetCoinbase(crypto.PubkeyToAddress(keys[0].PublicKey))
		}
		for j := 0; j < 3; j++ {
			send(keys[0], to, big.NewInt(lowTip))
			send(keys[1], to, big.NewInt(params.GWei))
		}
	})
}

// The tip suggestion ignores what the block producer pays itself and tips
// under 2 wei, as geth's gas price oracle does, so neither can pull the
// suggestion below what other senders pay.
func TestSuggestTipSkipsCoinbaseAndDust(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lowTip   int64
		coinbase bool
	}{
		{"coinbase sender", 5, true},
		{"tip under 2 wei", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := tipChain(t, tc.lowTip, tc.coinbase)
			if got := api.suggestTip(); got.Cmp(big.NewInt(params.GWei)) != 0 {
				t.Fatalf("suggested tip %s wei, want 1 gwei", got)
			}
		})
	}
}

// The tip suggestion is never below MinTip, and eth_gasPrice includes the
// raised tip. A tip above MinTip is not changed.
func TestSuggestTipMinimum(t *testing.T) {
	api := tipChain(t, 5, false) // without a minimum the suggestion is 5 wei
	baseFee := api.b.Chain.Head().BaseFee
	for _, tc := range []struct {
		name   string
		minTip uint64
		want   int64
	}{
		{"no minimum", 0, 5},
		{"tip above the minimum", 4, 5},
		{"tip below the minimum", 1_000_000, 1_000_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api.b.MinTip = tc.minTip
			tip, err := api.MaxPriorityFeePerGas(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if tip.ToInt().Cmp(big.NewInt(tc.want)) != 0 {
				t.Errorf("eth_maxPriorityFeePerGas = %s wei, want %d", tip.ToInt(), tc.want)
			}
			price, err := api.GasPrice(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if want := new(big.Int).Add(baseFee, big.NewInt(tc.want)); price.ToInt().Cmp(want) != 0 {
				t.Errorf("eth_gasPrice = %s wei, want %s", price.ToInt(), want)
			}
		})
	}
}

// The minimum also holds before the node has a head.
func TestSuggestTipMinimumWithoutHead(t *testing.T) {
	ch, err := chain.Open("", testutil.Config(), chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	api := NewEthAPI(&Backend{Chain: ch, MinTip: 1_000_000})
	if got := api.suggestTip(); got.Cmp(big.NewInt(1_000_000)) != 0 {
		t.Fatalf("suggested tip %s wei, want 1000000", got)
	}
}

// On 369 the tip suggestion follows erigon-pulse's oracle, which
// rpc.pulsechain.com runs: it skips tips under 1,000 gwei and transfers to
// self, samples the lowest 40% of each block's tips (at least 3), caps the
// answer at 1 PLS, and answers 50,000 gwei with no sample.
func TestSuggestTip369FollowsErigon(t *testing.T) {
	gwei := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(params.GWei)) }
	to := common.HexToAddress("0x1234")
	for _, tc := range []struct {
		name string
		fill func(keys []*ecdsa.PrivateKey, send func(*ecdsa.PrivateKey, common.Address, *big.Int))
		want *big.Int
	}{
		{
			// Market tips are 1,000 to 10,000 gwei. The lowest 40% of each block
			// are 1,000 to 4,000 gwei, and their 60th percentile is 3,000 gwei.
			// Geth's lowest 3 per block would give 2,000 gwei. The tips under
			// 1,000 gwei and the transfers to self would pull it lower.
			"lowest 40 percent, without dust and transfers to self",
			func(keys []*ecdsa.PrivateKey, send func(*ecdsa.PrivateKey, common.Address, *big.Int)) {
				self := crypto.PubkeyToAddress(keys[2].PublicKey)
				for j := int64(1); j <= 10; j++ {
					send(keys[0], to, gwei(1000*j))
				}
				for j := 0; j < 3; j++ {
					send(keys[1], to, gwei(999))
					send(keys[2], self, gwei(1000))
				}
			},
			gwei(3000),
		},
		{
			"capped at 1 PLS",
			func(keys []*ecdsa.PrivateKey, send func(*ecdsa.PrivateKey, common.Address, *big.Int)) {
				for j := 0; j < 3; j++ {
					send(keys[0], to, big.NewInt(2*params.Ether))
				}
			},
			big.NewInt(params.Ether),
		},
		{
			"no sample",
			func(keys []*ecdsa.PrivateKey, send func(*ecdsa.PrivateKey, common.Address, *big.Int)) {
				for j := 0; j < 3; j++ {
					send(keys[0], to, gwei(1))
				}
			},
			gwei(50_000),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := buildTipChain(t, 369, 3, func(_ *core.BlockGen, keys []*ecdsa.PrivateKey, send func(*ecdsa.PrivateKey, common.Address, *big.Int)) {
				tc.fill(keys, send)
			})
			if got := api.suggestTip(); got.Cmp(tc.want) != 0 {
				t.Fatalf("suggested tip %s wei, want %s", got, tc.want)
			}
		})
	}
}
