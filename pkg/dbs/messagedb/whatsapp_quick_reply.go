package messagedb

import (
	"errors"

	"github.com/influenzanet/messaging-service/pkg/types"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// ClaimWhatsAppQuickReply takes in a quick-reply tap on the archived message with the given
// wamid (matched on its hash, like the delivery statuses; see types.WAMIDHash). The tap is
// claimed only when the message was sent at or after sentSince and has no tap taken in yet: the
// check and the write (QuickReplyAt = at) are one conditional update, so of two taps processed
// at the same time exactly one is claimed.
//
// result says what happened (see types.QuickReplyClaimResult). userID is the account the
// message was sent to, whatever the result, or "" for an unknown message or one without an
// account. On an error, result is 0.
func (dbService *MessageDBService) ClaimWhatsAppQuickReply(instanceID, wamid string, sentSince, at int64) (userID string, result types.QuickReplyClaimResult, err error) {
	// An empty id has no hash, and must not reach the rows that have none.
	wamidHash := types.WAMIDHash(wamid)
	if wamidHash == "" {
		return "", types.QuickReplyUnknownMessage, nil
	}

	ctx, cancel := dbService.getContext()
	defer cancel()
	sent := dbService.collectionRefSentWhatsApp(instanceID)
	projection := bson.M{"userId": 1, "sentAt": 1, "quickReplyAt": 1}

	var row types.SentWhatsApp
	err = sent.FindOneAndUpdate(ctx,
		bson.M{
			"wamidHash":    wamidHash,
			"sentAt":       bson.M{"$gte": sentSince},
			"quickReplyAt": bson.M{"$exists": false},
		},
		bson.M{"$set": bson.M{"quickReplyAt": at}},
		options.FindOneAndUpdate().SetProjection(projection),
	).Decode(&row)
	if err == nil {
		return row.UserID, types.QuickReplyClaimed, nil
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return "", 0, err
	}

	// Not claimed: tell why.
	err = sent.FindOne(ctx, bson.M{"wamidHash": wamidHash}, options.FindOne().SetProjection(projection)).Decode(&row)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return "", types.QuickReplyUnknownMessage, nil
	}
	if err != nil {
		return "", 0, err
	}
	switch {
	case row.QuickReplyAt != 0:
		return row.UserID, types.QuickReplyAlreadyTaken, nil
	default:
		return row.UserID, types.QuickReplyTooOld, nil
	}
}

// ReleaseWhatsAppQuickReply undoes ClaimWhatsAppQuickReply after acting on the tap failed for a
// reason that may pass, so that Meta's retry of the same notification can claim it again. Only
// the claim made at `at` is removed: a later claim is left alone.
func (dbService *MessageDBService) ReleaseWhatsAppQuickReply(instanceID, wamid string, at int64) error {
	wamidHash := types.WAMIDHash(wamid)
	if wamidHash == "" {
		return nil
	}
	ctx, cancel := dbService.getContext()
	defer cancel()
	_, err := dbService.collectionRefSentWhatsApp(instanceID).UpdateOne(ctx,
		bson.M{"wamidHash": wamidHash, "quickReplyAt": at},
		bson.M{"$unset": bson.M{"quickReplyAt": ""}},
	)
	return err
}
