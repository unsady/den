package transcribe

import (
	"strings"
)

// Model is a speech-to-text model den can download and run with
// transcribe-cli. Each is pinned to a revision and checked by its digest.
type Model struct {
	ID       string
	Repo     string
	Revision string
	File     string
	Size     int64
	SHA256   string
	// Languages it understands, as ISO codes; nil means almost any.
	Languages []string
}

// Catalog lists the models DEN_VOICE_MODEL can name. The GGUF files are
// handy-computer's conversions, the ones Hex ships.
var Catalog = []Model{
	{
		ID:       "whisper-small",
		Repo:     "handy-computer/whisper-small-gguf",
		Revision: "4afdc7942ecf1997f359deae48a63506b062eac4",
		File:     "whisper-small-Q8_0.gguf",
		Size:     269_751_136,
		SHA256:   "9b9c8811bbcc82a7766f0fb0925614bdacb0923b2cc630daeac17108b655b860",
	},
	{
		ID:       "whisper-large-v3-turbo",
		Repo:     "handy-computer/whisper-large-v3-turbo-gguf",
		Revision: "d222c9f621c1128299248f2ded4d8a1820519780",
		File:     "whisper-large-v3-turbo-Q8_0.gguf",
		Size:     886_381_824,
		SHA256:   "d5e65f2b0828802ae2c231673d31982cebe3a778c95d9494a9f3efee6bd17448",
	},
	{
		ID:        "gigaam-v3",
		Repo:      "handy-computer/gigaam-v3-e2e-rnnt-gguf",
		Revision:  "3efd5b39882ceadca5570a8fb9fa1a2c801d6d6d",
		File:      "gigaam-v3-e2e-rnnt-Q8_0.gguf",
		Size:      273_724_832,
		SHA256:    "78d63b47723b7f8d78c6113a6ef983b5a86e2a86f6c273e1f5cb6967b1c4467a",
		Languages: []string{"ru"},
	},
	{
		ID:       "parakeet-v3",
		Repo:     "handy-computer/parakeet-tdt-0.6b-v3-gguf",
		Revision: "85ac09ea12fc4b1112fa76810059364bc6adc9de",
		File:     "parakeet-tdt-0.6b-v3-Q8_0.gguf",
		Size:     739_508_576,
		SHA256:   "5859f77944efcd8eafa23a6350731960b2b55b2203df51f319665c807d802cc7",
		Languages: []string{
			"bg", "hr", "cs", "da", "nl", "en", "et", "fi", "fr", "de", "el", "hu", "it",
			"lv", "lt", "mt", "pl", "pt", "ro", "ru", "sk", "sl", "es", "sv", "uk",
		},
	},
	{
		ID:        "parakeet-unified-en",
		Repo:      "handy-computer/parakeet-unified-en-0.6b-gguf",
		Revision:  "7e948f21b7bdbac698d3318db9d350f1096f3b6c",
		File:      "parakeet-unified-en-0.6b-Q8_0.gguf",
		Size:      731_357_568,
		SHA256:    "4b50b6dd862bf6e346929aaf4f5eaacec003bfa3f56462d6c874b41ef2f38795",
		Languages: []string{"en"},
	},
	{
		ID:       "cohere-transcribe-2-nano",
		Repo:     "handy-computer/cohere-transcribe-2.0-nano-gguf",
		Revision: "e964315c3683c5c767418452ccce0819f455ac11",
		File:     "cohere-transcribe-2.0-nano-Q8_0.gguf",
		Size:     527_797_280,
		SHA256:   "2afb16bce03e75f2c25aefc3dbc0eaba8734a98a6ddb3bba50147d6b6fcbcd89",
		Languages: []string{
			"en", "fr", "de", "es", "it", "pt", "nl", "pl", "el", "ar", "ja", "zh", "vi", "ko",
		},
	},
}

// Find returns the catalog's model id.
func Find(id string) (Model, bool) {
	for _, m := range Catalog {
		if m.ID == id {
			return m, true
		}
	}
	return Model{}, false
}

// IDs lists the catalog's models for messages.
func IDs() string {
	ids := make([]string, len(Catalog))
	for i, m := range Catalog {
		ids[i] = m.ID
	}
	return strings.Join(ids, ", ")
}
