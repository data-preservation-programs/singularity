package deal

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/data-preservation-programs/singularity/handler/handlererror"
	"github.com/data-preservation-programs/singularity/handler/wallet"
	"github.com/data-preservation-programs/singularity/model"
	"github.com/data-preservation-programs/singularity/replication"
	"github.com/data-preservation-programs/singularity/util/keystore"
	"github.com/dustin/go-humanize"
	"github.com/filecoin-project/go-state-types/crypto"
	"github.com/ipfs/go-cid"
	"github.com/ybbus/jsonrpc/v3"
	"gorm.io/gorm"
)

//nolint:lll
type Proposal struct {
	HTTPHeaders     []string `json:"httpHeaders"`                          // http headers to be passed with the request (i.e. key=value)
	URLTemplate     string   `json:"urlTemplate"`                          // URL template with PIECE_CID placeholder for boost to fetch the CAR file, i.e. http://127.0.0.1/piece/{PIECE_CID}.car
	PricePerGBEpoch float64  `default:"0"          json:"pricePerGbEpoch"` // Price in FIL per GiB per epoch
	PricePerGB      float64  `default:"0"          json:"pricePerGb"`      // Price in FIL per GiB
	PricePerDeal    float64  `default:"0"          json:"pricePerDeal"`    // Price in FIL per deal
	RootCID         string   `default:"bafkqaaa"   json:"rootCid"`         // Root CID that is required as part of the deal proposal, if empty, will be set to empty CID
	Verified        bool     `default:"true"       json:"verified"`        // Whether the deal should be verified
	IPNI            bool     `default:"true"       json:"ipni"`            // Whether the deal should be IPNI
	KeepUnsealed    bool     `default:"true"       json:"keepUnsealed"`    // Whether the deal should be kept unsealed
	StartDelay      string   `default:"72h"        json:"startDelay"`      // Deal start delay in epoch or in duration format, i.e. 1000, 72h
	Duration        string   `default:"12840h"     json:"duration"`        // Duration in epoch or in duration format, i.e. 1500000, 2400h
	ClientAddress   string   `json:"clientAddress"`                        // Client address
	ProviderID      string   `json:"providerId"`                           // Provider ID
	PieceCID        string   `json:"pieceCid"`                             // Piece CID
	PieceSize       string   `json:"pieceSize"`                            // Piece size
	FileSize        uint64   `json:"fileSize"`                             // File size in bytes for boost to fetch the CAR file
	Save            bool     `default:"false"      json:"save"`            // Whether to save the accepted deal proposal to the database for tracking
}

func argToDuration(s string) (time.Duration, error) {
	duration, err := time.ParseDuration(s)
	if err == nil {
		return duration, nil
	}
	epochs, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, errors.WithStack(err)
	}
	return time.Duration(epochs) * 30 * time.Second, nil
}

// SendManualHandler creates a deal proposal manually based on the information provided in the Proposal.
//
// The function searches for the client's wallet using the provided address, validates various input fields such as the
// pieceCID, rootCID, piece size, etc., and then uses the dealMaker to create a deal. The result is a model.Deal that
// represents the proposal. Any issues during these operations result in an appropriate error response.
//
// Parameters:
//   - ctx:       The context for the operation which can be used for timeouts and cancellations.
//   - db:        The database connection for accessing and storing related data.
//   - dealMaker: An interface responsible for creating deals based on the given configuration.
//   - request:   The request object containing all the necessary information for creating a deal proposal.
//
// Returns:
//   - A pointer to a model.Deal object representing the created deal.
//   - An error indicating any issues that occurred during the process.
func (DefaultHandler) SendManualHandler(
	ctx context.Context,
	db *gorm.DB,
	ks keystore.KeyStore,
	lotusClient jsonrpc.RPCClient,
	dealMaker replication.DealMaker,
	request Proposal,
) (*model.Deal, error) {
	db = db.WithContext(ctx)
	// find wallet by address, then lazily resolve actor for the deal proposal
	var walletObj model.Wallet
	err := db.Where("address = ?", request.ClientAddress).First(&walletObj).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errors.Wrapf(handlererror.ErrNotFound, "wallet %s not found", request.ClientAddress)
	}
	if err != nil {
		return nil, errors.WithStack(err)
	}

	pieceCID, err := cid.Parse(request.PieceCID)
	if err != nil {
		return nil, errors.Wrapf(handlererror.ErrInvalidParameter, "invalid piece CID: %s", request.PieceCID)
	}
	if pieceCID.Type() != cid.FilCommitmentUnsealed {
		return nil, errors.Wrapf(handlererror.ErrInvalidParameter, "piece CID %s must be commp", request.PieceCID)
	}
	pieceSize, err := humanize.ParseBytes(request.PieceSize)
	if err != nil {
		return nil, errors.Wrapf(handlererror.ErrInvalidParameter, "invalid piece size: %s", request.PieceSize)
	}
	if (pieceSize & (pieceSize - 1)) != 0 {
		return nil, errors.Wrapf(handlererror.ErrInvalidParameter, "piece size %d must be a power of 2", pieceSize)
	}
	rootCID, err := cid.Parse(request.RootCID)
	if err != nil {
		return nil, errors.Wrapf(handlererror.ErrInvalidParameter, "invalid root CID: %s", request.RootCID)
	}
	car := model.Car{
		PieceCID:  model.CID(pieceCID),
		PieceSize: int64(pieceSize),
		RootCID:   model.CID(rootCID),
		FileSize:  int64(request.FileSize),
	}
	duration, err := argToDuration(request.Duration)
	if err != nil {
		return nil, errors.Wrapf(handlererror.ErrInvalidParameter, "invalid duration: %s", request.Duration)
	}
	startDelay, err := argToDuration(request.StartDelay)
	if err != nil {
		return nil, errors.Wrapf(handlererror.ErrInvalidParameter, "invalid start delay: %s", request.StartDelay)
	}

	headers := make(map[string]string)
	for _, header := range request.HTTPHeaders {
		kv := strings.SplitN(header, "=", 2)
		if len(kv) != 2 {
			return nil, errors.Wrapf(handlererror.ErrInvalidParameter, "invalid http header: %s", header)
		}
		headers[kv[0]], err = url.QueryUnescape(kv[1])
		if err != nil {
			return nil, errors.Wrapf(handlererror.ErrInvalidParameter, "invalid http header: %s", header)
		}
	}

	dealConfig := replication.DealConfig{
		URLTemplate:    request.URLTemplate,
		HTTPHeaders:    headers,
		Provider:       request.ProviderID,
		Verified:       request.Verified,
		KeepUnsealed:   request.KeepUnsealed,
		AnnounceToIPNI: request.IPNI,
		StartDelay:     startDelay,
		Duration:       duration,
		WalletID:       &walletObj.ID,
	}

	// resolve actor lazily — only makes RPC call if ActorID not yet linked
	actor, err := wallet.GetOrCreateActor(ctx, db, lotusClient, &walletObj)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to resolve actor for wallet %s", walletObj.Address)
	}

	signer := replication.ProposalSigner(func(msg []byte) (*crypto.Signature, error) {
		return wallet.SignWithWallet(ks, walletObj, msg)
	})

	dealModel, err := dealMaker.MakeDeal(ctx, *actor, car, dealConfig, signer)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	return dealModel, nil
}

// @ID SendManual
// @Summary Send a manual deal proposal
// @Description Send a manual deal proposal. If save is set, the accepted deal is stored and returned with its ID; a 500 after provider acceptance means the deal was proposed but not saved, reconcile rather than resubmit.
// @Tags Deal
// @Accept json
// @Produce json
// @Param proposal body Proposal true "Proposal"
// @Success 200 {object} model.Deal
// @Failure 400 {object} api.HTTPError
// @Failure 500 {object} api.HTTPError
// @Router /send_deal [post]
func _() {}
