package baseapp_test

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/stretchr/testify/require"

	storetypes "cosmossdk.io/store/types"

	"github.com/cosmos/cosmos-sdk/baseapp"
	baseapptestutil "github.com/cosmos/cosmos-sdk/baseapp/testutil"
	"github.com/cosmos/cosmos-sdk/client"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

const (
	blockTxs       = 500
	positionTxGas  = 50_000
	positionMaxGas = 2_000_000
)

// positionTx encodes the same bytes on every run, unlike newTxCounter. Its memo is its
// position in the block.
func positionTx(tb testing.TB, cfg client.TxConfig, position int, msgs ...sdk.Msg) []byte {
	tb.Helper()

	builder := cfg.NewTxBuilder()
	require.NoError(tb, builder.SetMsgs(msgs...))
	builder.SetMemo(strconv.Itoa(position))
	bz, err := cfg.TxEncoder()(builder.GetTx())
	require.NoError(tb, err)
	return bz
}

func positionMsg(counter int, fail bool) sdk.Msg {
	return &baseapptestutil.MsgCounter{Counter: int64(counter), FailOnHandler: fail, Signer: sdk.AccAddress("position____________").String()}
}

// positionBlock mixes txs that work, have more messages, fail in the ante handler, fail in
// their last message and don't decode.
func positionBlock(tb testing.TB, cfg client.TxConfig) [][]byte {
	tb.Helper()

	txs := make([][]byte, blockTxs)
	for i := range txs {
		switch i % 10 {
		case 3:
			txs[i] = positionTx(tb, cfg, i, positionMsg(i, false), positionMsg(i, false), positionMsg(i, false))
		case 5:
			txs[i] = positionTx(tb, cfg, i, positionMsg(-1, false)) // The ante handler rejects it.
		case 7:
			txs[i] = positionTx(tb, cfg, i, positionMsg(i, false), positionMsg(i, true))
		case 9:
			txs[i] = []byte("not a tx " + strconv.Itoa(i))
		default:
			txs[i] = positionTx(tb, cfg, i, positionMsg(i, false))
		}
	}
	return txs
}

// contextLayers counts the values stacked on a context. A lookup walks through all of them.
func contextLayers(ctx sdk.Context) int {
	return strings.Count(fmt.Sprint(ctx.Context()), ".WithValue(")
}

type positionListener struct {
	check func(where string, ctx sdk.Context)
}

func (l positionListener) ListenFinalizeBlock(ctx context.Context, _ abci.RequestFinalizeBlock, _ abci.ResponseFinalizeBlock) error {
	l.check("listen finalize block", sdk.UnwrapSDKContext(ctx))
	return nil
}

func (l positionListener) ListenCommit(ctx context.Context, _ abci.ResponseCommit, _ []*storetypes.StoreKVPair) error {
	l.check("listen commit", sdk.UnwrapSDKContext(ctx))
	return nil
}

func TestTransactionIndexAcrossBlocks(t *testing.T) {
	var (
		layers  []int           // Of each tx that got to the ante handler in this block.
		outside map[string]bool // The places outside of a block's txs that were checked.
	)
	checkOutside := func(where string, ctx sdk.Context) {
		index, ok := baseapp.TransactionIndex(ctx)
		require.False(t, ok, "%s has tx index %d", where, index)
		require.Zero(t, contextLayers(ctx), where)
		outside[where] = true
	}
	// checkTx returns the index a tx should see, which is only there when a block runs it.
	checkTx := func(where string, ctx sdk.Context, position int) uint32 {
		index, ok := baseapp.TransactionIndex(ctx)
		if ctx.ExecMode() != sdk.ExecModeFinalize {
			require.False(t, ok, "%s has tx index %d", where, index)
			outside[fmt.Sprintf("%s, mode %d", where, ctx.ExecMode())] = true
			return 0
		}
		require.True(t, ok)
		require.EqualValues(t, position, index)
		return index
	}

	suite := NewBaseAppSuite(t, func(app *baseapp.BaseApp) {
		app.SetPreBlocker(func(ctx sdk.Context, _ *abci.RequestFinalizeBlock) (*sdk.ResponsePreBlock, error) {
			checkOutside("pre block", ctx)
			return &sdk.ResponsePreBlock{ConsensusParamsChanged: true}, nil
		})
		app.SetBeginBlocker(func(ctx sdk.Context) (sdk.BeginBlock, error) {
			checkOutside("begin block", ctx)
			ctx.KVStore(capKey1).Set([]byte("begin"), []byte(strconv.FormatInt(ctx.BlockHeight(), 10)))
			return sdk.BeginBlock{}, nil
		})
		app.SetAnteHandler(func(ctx sdk.Context, tx sdk.Tx, _ bool) (sdk.Context, error) {
			position, err := strconv.Atoi(tx.(sdk.TxWithMemo).GetMemo())
			require.NoError(t, err)
			index := checkTx("ante", ctx, position)
			if ctx.ExecMode() == sdk.ExecModeFinalize {
				layers = append(layers, contextLayers(ctx))
			}
			ctx = ctx.WithGasMeter(storetypes.NewGasMeter(positionTxGas))
			store := ctx.KVStore(capKey1)
			store.Set([]byte("last ante"), binary.BigEndian.AppendUint32(nil, index))
			ctx.EventManager().EmitEvent(sdk.NewEvent("ante", sdk.NewAttribute("index", strconv.Itoa(int(index)))))
			if tx.GetMsgs()[0].(*baseapptestutil.MsgCounter).Counter < 0 {
				return ctx, errors.New("ante rejected")
			}
			return ctx, nil
		})
		app.SetEndBlocker(func(ctx sdk.Context) (sdk.EndBlock, error) {
			checkOutside("end block", ctx)
			last := ctx.KVStore(capKey1).Get([]byte("last ante"))
			return sdk.EndBlock{Events: []abci.Event{{Type: "end", Attributes: []abci.EventAttribute{
				{Key: "last", Value: fmt.Sprintf("%X", last)},
				{Key: "gas", Value: strconv.FormatUint(ctx.BlockGasMeter().GasConsumed(), 10)},
			}}}}, nil
		})
		app.SetPrecommiter(func(ctx sdk.Context) { checkOutside("precommit", ctx) })
		app.SetPrepareCheckStater(func(ctx sdk.Context) { checkOutside("prepare check state", ctx) })
		app.SetStreamingManager(storetypes.StreamingManager{ABCIListeners: []storetypes.ABCIListener{positionListener{check: checkOutside}}})
		app.SetProcessProposal(func(ctx sdk.Context, req *abci.RequestProcessProposal) (*abci.ResponseProcessProposal, error) {
			checkOutside("process proposal", ctx)
			_, err := app.ProcessProposalVerifyTx(req.Txs[0])
			require.NoError(t, err)
			return &abci.ResponseProcessProposal{Status: abci.ResponseProcessProposal_ACCEPT}, nil
		})
	})
	baseapptestutil.RegisterCounterServer(suite.baseApp.MsgServiceRouter(), mockCounterServer{
		incrementCounterFn: func(goCtx context.Context, msg *baseapptestutil.MsgCounter) (*baseapptestutil.MsgCreateCounterResponse, error) {
			ctx := sdk.UnwrapSDKContext(goCtx)
			index := checkTx("message", ctx, int(msg.Counter))
			path := baseapp.MessagePath(ctx)
			require.Len(t, path, 1)

			// The index and path go in the store, so the app hash covers them.
			store := ctx.KVStore(capKey2)
			key := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, index), path[0])
			store.Set(key, append(store.Get(key), ctx.KVStore(capKey1).Get([]byte("begin"))...))
			ctx.EventManager().EmitEvent(sdk.NewEvent("position", sdk.NewAttribute("at", fmt.Sprintf("%X", key))))
			if msg.FailOnHandler {
				return nil, errors.New("message rejected")
			}
			return &baseapptestutil.MsgCreateCounterResponse{}, nil
		},
	})

	app := suite.baseApp
	_, err := app.InitChain(&abci.RequestInitChain{ConsensusParams: &cmtproto.ConsensusParams{
		Block: &cmtproto.BlockParams{MaxGas: positionMaxGas},
	}})
	require.NoError(t, err)

	txs := positionBlock(t, suite.txConfig)

	// How the tx index gets to a tx must never change what a block does. These were made when
	// every tx still added its index on top of the ones before it.
	expected := []struct{ appHash, response string }{
		{"7543D00125AE93C5F001FB96BFC42BB72797BA017219410CAD40CF7DDFD626AD", "9A7C90310788FCE3E5C07EC2FF7A79F9012E5636BECBEF2ACF4C30A3E838DAB8"},
		{"466B82393D1F1EC752FFE796E3057A025B1398563A500DE0E495A54B6308794C", "7C5B61D78A1CF391284C8851C24F9FFE845A73522A8974F5B426B371FD982C6A"},
		{"6861F06D1FAE886F2740E1FAE5D05894176E1142F7B85B6A7435DF78D9D7922E", "718AB308F36A6C6D6D44898540C5EAAB14771781C55656818E62E688763CBCB5"},
	}
	places := map[string]bool{
		"process proposal": true, "pre block": true, "begin block": true, "end block": true, "after block": true,
		"listen finalize block": true, "precommit": true, "listen commit": true, "prepare check state": true, "query": true,
	}
	for _, mode := range []sdk.ExecMode{sdk.ExecModeProcessProposal, sdk.ExecModeCheck, sdk.ExecModeSimulate} {
		places[fmt.Sprintf("ante, mode %d", mode)] = true
	}
	places[fmt.Sprintf("message, mode %d", sdk.ExecModeSimulate)] = true
	for i, want := range expected {
		height := int64(i + 1)
		layers, outside = nil, map[string]bool{}

		_, err = app.ProcessProposal(&abci.RequestProcessProposal{Height: height, Txs: txs})
		require.NoError(t, err)
		res, err := app.FinalizeBlock(&abci.RequestFinalizeBlock{Height: height, Txs: txs})
		require.NoError(t, err)
		checkOutside("after block", getFinalizeBlockStateCtx(app))

		// The block's state is still there, none of these should see it.
		check, err := app.CheckTx(&abci.RequestCheckTx{Tx: txs[0], Type: abci.CheckTxType_New})
		require.NoError(t, err)
		require.True(t, check.IsOK(), check.Log)
		_, _, err = app.Simulate(txs[0])
		require.NoError(t, err)

		_, err = app.Commit()
		require.NoError(t, err)
		query, err := app.CreateQueryContext(height, false)
		require.NoError(t, err)
		checkOutside("query", query)

		require.Len(t, res.TxResults, blockTxs)
		codes := map[uint32]int{}
		for _, result := range res.TxResults {
			codes[result.Code]++
		}
		// Each kind of tx is there, and the last ones don't fit in the block's gas.
		for _, code := range []uint32{0, 1, sdkerrors.ErrTxDecode.ABCICode(), sdkerrors.ErrOutOfGas.ABCICode()} {
			require.NotZero(t, codes[code], "code %d", code)
		}
		require.Equal(t, places, outside)

		// A tx deep in the block has as much context to look through as the first one, so its
		// place in the block doesn't make it slower.
		for n, count := range layers {
			require.Equal(t, 1, count, "tx %d that ran", n)
		}

		bz, err := res.Marshal()
		require.NoError(t, err)
		require.Equal(t, want.appHash, fmt.Sprintf("%X", res.AppHash))
		require.Equal(t, want.response, fmt.Sprintf("%X", sha256.Sum256(bz)))
	}
}

// BenchmarkFinalizeBlockTxs reports the time per tx, which shouldn't grow with the block.
func BenchmarkFinalizeBlockTxs(b *testing.B) {
	for _, count := range []int{1_000, 10_000} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			suite := NewBaseAppSuite(b)
			baseapptestutil.RegisterCounterServer(suite.baseApp.MsgServiceRouter(), mockCounterServer{
				incrementCounterFn: func(goCtx context.Context, _ *baseapptestutil.MsgCounter) (*baseapptestutil.MsgCreateCounterResponse, error) {
					// A value that isn't there is looked for in every layer.
					if goCtx.Value("missing") != nil {
						return nil, errors.New("unexpected value")
					}
					return &baseapptestutil.MsgCreateCounterResponse{}, nil
				},
			})
			_, err := suite.baseApp.InitChain(&abci.RequestInitChain{ConsensusParams: &cmtproto.ConsensusParams{}})
			require.NoError(b, err)
			txs := make([][]byte, count)
			for i := range txs {
				txs[i] = positionTx(b, suite.txConfig, i, positionMsg(i, false))
			}

			b.ResetTimer()
			for i := range b.N {
				res, err := suite.baseApp.FinalizeBlock(&abci.RequestFinalizeBlock{Height: int64(i + 1), Txs: txs})
				require.NoError(b, err)
				require.True(b, res.TxResults[count-1].IsOK())
				_, err = suite.baseApp.Commit()
				require.NoError(b, err)
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*count), "ns/tx")
		})
	}
}
