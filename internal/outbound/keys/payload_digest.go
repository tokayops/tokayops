package keys

import (
	"bytes"
	"crypto/sha256"
)

// KnowsPayloadSchema says whether this build has a shape for the pair.
//
// Asked BEFORE the payload is read, and separately, because the two failures
// are not the same failure. A pair this build has no shape for is almost
// certainly a row from a newer one - the upgrade is stop-the-world, a rollback
// is not - and ending that commitment destroys work the newer build was about
// to do. Bytes that will not parse under a shape this build DOES have are
// damage a person fixes, and the commitment ends visibly.
//
// Collapsing them, which is what asking PayloadDigest alone does, makes the
// first look like the second.
//
// "Has a shape for" means can execute, not merely can parse. Version 2 of the
// escalation payload has its shape below and no executor yet: the channels
// still draw from version 1, and the planner still writes it. Until they move,
// a version 2 row can only have come from a build that is ahead, and the
// answer for it is the answer for any such row - leave it where it is.
func KnowsPayloadSchema(kind Kind, schemaVersion int) bool {
	switch kind {
	case KindEscalation, KindEscalationReplay:
		// Both: version 1 rows live as long as their cards do, and this
		// build writes version 2 and executes its flag.
		return schemaVersion == EscalationPayloadV1{}.SchemaVersion() ||
			schemaVersion == EscalationPayloadV2{}.SchemaVersion()
	case KindHandoff:
		// Version 1 rows are announcements admitted before the call fact.
		// Version 2 is what this build writes when it has taken that fact,
		// and both channels draw it.
		return schemaVersion == HandoffPayloadV1{}.SchemaVersion() ||
			schemaVersion == HandoffPayloadV2{}.SchemaVersion()
	case KindWebhookEvent, KindWebhookReplay:
		return schemaVersion == WebhookPayloadV1{}.SchemaVersion()
	default:
		return false
	}
}

// payloadDigestProtocol is the domain separator of the standalone payload
// digest. Its own, and not shared with the intent fingerprint: a digest that
// reused another protocol's material would collide with a slice of it.
const payloadDigestProtocol = "outbound_payload_digest/v1"

// PayloadDigest is what a commitment's payload was when it was admitted.
//
// The admission stores it on the commitment; every attempt recomputes it from
// the payload on the row and compares. Without it there is nothing to compare
// against: the payload is not in the business key, and its wire form reaches
// only the intent fingerprint, which an attempt does not recompute. A payload
// swapped for a DIFFERENT valid one - the same recipient, another team name,
// another interactive flag - would pass every other check and change what goes
// out.
//
// It is the CANONICAL encoding that is hashed, not the stored bytes: two
// spellings of one value have to give one digest, which is the whole reason
// the codec exists. Reordered JSON keys are the same payload.
//
// The digest carries no version of its own. The rule is pinned to
// payload_schema_version, which is inside the material: a new schema is a new
// encoder and therefore a different digest, which is what it should be.
func PayloadDigest(kind Kind, schemaVersion int, raw []byte) ([]byte, error) {
	payload, err := decodePayload(kind, schemaVersion, raw)
	if err != nil {
		return nil, err
	}

	var material bytes.Buffer
	encStr(&material, payloadDigestProtocol)
	encStr(&material, string(kind))
	enc(&material, int64Bytes(int64(schemaVersion)))
	if err := payload.encode(&material); err != nil {
		return nil, err
	}
	digest := sha256.Sum256(material.Bytes())
	return digest[:], nil
}

// Payload is a stored payload that can be canonicalised.
//
// The set of shapes is CLOSED even though the interface is exported: encode is
// unexported, so only this package can satisfy it. A caller free to supply its
// own encoder would be a caller free to give two different commitments one
// digest, which is the one thing the codec exists to prevent.
type Payload interface {
	// SchemaVersion is the shape this payload is in, stored on the commitment
	// so a later schema is readable rather than guessed at.
	SchemaVersion() int
	encode(buf *bytes.Buffer) error
}

// decodePayload reads a stored payload as the shape its commitment says it is.
//
// The pair decides, not the schema version alone: two kinds may both be at
// version 1 and mean entirely different things, and picking the decoder by
// version would read one as the other.
func decodePayload(kind Kind, schemaVersion int, raw []byte) (Payload, error) {
	switch kind {
	case KindEscalation, KindEscalationReplay:
		// By the row's OWN schema, never the neutral reader: the digest was
		// taken over the encoder of the version admitted, and a version 1 row
		// read as version 2 would digest differently and fail every attempt.
		switch schemaVersion {
		case EscalationPayloadV1{}.SchemaVersion():
			decoded, err := DecodeEscalationPayloadV1(schemaVersion, raw)
			if err != nil {
				return nil, err
			}
			return decoded, nil
		case EscalationPayloadV2{}.SchemaVersion():
			decoded, err := DecodeEscalationPayloadV2(schemaVersion, raw)
			if err != nil {
				return nil, err
			}
			return decoded, nil
		default:
			return nil, contractf("payload schema %d is not one this build canonicalises",
				schemaVersion)
		}
	case KindHandoff:
		// By the row's OWN schema, never the neutral reader: the digest was
		// taken over the encoder of the version admitted, and a version 1 row
		// read as version 2 would digest differently and fail every attempt.
		switch schemaVersion {
		case HandoffPayloadV1{}.SchemaVersion():
			decoded, err := DecodeHandoffPayloadV1(schemaVersion, raw)
			if err != nil {
				return nil, err
			}
			return decoded, nil
		case HandoffPayloadV2{}.SchemaVersion():
			decoded, err := DecodeHandoffPayloadV2(schemaVersion, raw)
			if err != nil {
				return nil, err
			}
			return decoded, nil
		default:
			return nil, contractf("payload schema %d is not one this build canonicalises",
				schemaVersion)
		}
	case KindWebhookEvent, KindWebhookReplay:
		decoded, err := DecodeWebhookPayloadV1(schemaVersion, raw)
		if err != nil {
			return nil, err
		}
		return decoded, nil
	default:
		return nil, contractf(
			"this build has no payload shape for a %q commitment", kind)
	}
}
