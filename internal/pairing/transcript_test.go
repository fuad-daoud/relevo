package pairing

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/fuad-daoud/relevo/internal/keys"
)

func fixedParties() (party, party) {
	return party{ID: "01JLAPTOP", Name: "laptop", Key: fixedKey(1).Public, Nonce: bytes.Repeat([]byte{3}, nonceSize)},
		party{ID: "01JZEN", Name: "zen", Key: fixedKey(2).Public, Nonce: bytes.Repeat([]byte{4}, nonceSize)}
}

// TestTranscriptAndProofsArePinned holds the bytes both machines must agree on.
// The values were computed by another implementation, from the definition alone:
//
//	T = SHA-256("relevo-join-1\0" || lp(fingerprint) || lp(idJ) lp(nameJ) lp(keyJ) lp(nonceJ)
//	            || lp(idI) lp(nameI) lp(keyI) lp(nonceI))
//
// where lp puts the length in front as 8 bytes, big-endian, the fingerprint is
// its text, and a key and a nonce are their 32 bytes.
func TestTranscriptAndProofsArePinned(t *testing.T) {
	joiner, inviter := fixedParties()
	got := transcript(keys.Fingerprint([]byte("abc")), joiner, inviter)
	const want = "7c48b6d31a2b473faf30ba17a8b3be0765b988106cd4f812c129a92ffdc32b7f"
	if hex.EncodeToString(got[:]) != want {
		t.Fatalf("T = %x, want %s", got, want)
	}

	code, err := ParseCode("AAAQEAYEAUDAOCAJBIFQYDIOB4")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		as             role
		seed           byte
		mac, signature string
	}{
		{asJoiner, 1, "98a1f1614f52e24f36081099197b29a9e327824b28a35686ed98fff4b1e9254f",
			"04e8d257a2e67a2a4cc5513c40271a9600bbaa8322c68ebb2695c93d4748570436870088a7016ea60cb9beff1ce1abc1734f7b8d8aaf70f9feeea33a36eb2507"},
		{asInviter, 2, "9bd4e368f9ae1e7a54958bf528794dff91ae3b90e27c8e100a394a93baf0c7de",
			"4de98ba7be2e4c826a427b308837fe70b5229ddf150f4f80fd727781ec96572ce2adf988dabc9fc301726a51d6061d37ff8287e23bc7397828ea8f19eafd3705"},
	} {
		p := prove(code, tc.as, fixedKey(tc.seed), got)
		if hex.EncodeToString(p.MAC) != tc.mac || hex.EncodeToString(p.Signature) != tc.signature {
			t.Errorf("%s proof = %x %x, want %s %s", tc.as, p.MAC, p.Signature, tc.mac, tc.signature)
		}
		if !p.proves(code, tc.as, fixedKey(tc.seed).Public, got) {
			t.Errorf("the pinned %s proof does not prove", tc.as)
		}
	}
}

func TestAnyChangedFieldChangesTheTranscript(t *testing.T) {
	fp := keys.Fingerprint([]byte("abc"))
	joiner, inviter := fixedParties()
	seen := map[[32]byte]string{transcript(fp, joiner, inviter): "the original"}
	add := func(name string, sum [32]byte) {
		if other, dup := seen[sum]; dup {
			t.Errorf("%s gives the transcript of %s", name, other)
		}
		seen[sum] = name
	}
	add("another certificate", transcript(keys.Fingerprint([]byte("abd")), joiner, inviter))
	add("swapped sides", transcript(fp, inviter, joiner))
	other := party{ID: "01JOTHER", Name: "other", Key: fixedKey(9).Public, Nonce: bytes.Repeat([]byte{9}, nonceSize)}
	for name, change := range map[string]func(*party){
		"id":    func(p *party) { p.ID = other.ID },
		"name":  func(p *party) { p.Name = other.Name },
		"key":   func(p *party) { p.Key = other.Key },
		"nonce": func(p *party) { p.Nonce = other.Nonce },
		// A byte moved over the border between two fields.
		"border": func(p *party) { p.ID, p.Name = p.ID+p.Name[:1], p.Name[1:] },
	} {
		j, i := fixedParties()
		change(&j)
		add("the joiner's "+name, transcript(fp, j, inviter))
		change(&i)
		add("the inviter's "+name, transcript(fp, joiner, i))
	}
}

// TestAProofNeedsBothHalvesAndItsRole pins that neither the code nor the key is
// enough alone, and that one side's proof is not the other's.
func TestAProofNeedsBothHalvesAndItsRole(t *testing.T) {
	joiner, inviter := fixedParties()
	sum := transcript("sha256:x", joiner, inviter)
	code, key := Code{1}, fixedKey(1)
	good := prove(code, asJoiner, key, sum)
	for name, p := range map[string]proof{
		"another code":      {MAC: prove(Code{2}, asJoiner, key, sum).MAC, Signature: good.Signature},
		"another key":       {MAC: good.MAC, Signature: prove(code, asJoiner, fixedKey(2), sum).Signature},
		"the other role":    prove(code, asInviter, key, sum),
		"another join":      prove(code, asJoiner, key, transcript("sha256:y", joiner, inviter)),
		"nothing":           {},
		"a shorter code":    {MAC: good.MAC[:31], Signature: good.Signature},
		"a shorter keyhalf": {MAC: good.MAC, Signature: good.Signature[:63]},
	} {
		if p.proves(code, asJoiner, key.Public, sum) {
			t.Errorf("a proof with %s proves", name)
		}
	}
}
