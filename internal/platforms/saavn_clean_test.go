package platforms

import "testing"

func TestSaavnCleanTitle(t *testing.T) {
	cases := map[string]string{
		"Symt - Pyar Di Ganderi OFFICIAL":                                                   "Symt - Pyar Di Ganderi",
		"Symt- Dil Ki Ankhon.mov":                                                           "Symt- Dil Ki Ankhon",
		"Aankhein Khuli Song | Mohabbatein | Shah Rukh Khan, Aishwarya Rai | Lata Mangeshkar": "Aankhein Khuli",
		"KHAAB | AKHIL | PARMISH VERMA |  PUNJABI SONG 2025 | CROWN RECORDS | LATEST PUNJABI 2025 |": "KHAAB AKHIL",
		"Tareefan - Harnoor (Official Video) | Jaymeet | New Punjabi Song 2022 | Latest Punjabi Song 2022 |": "Tareefan - Harnoor",
		"Jatta (HD Video) | Harnoor | MXRCI | New Punjabi Song 2024 | Punjabi Romantic Song 2024":           "Jatta Harnoor",
		"Lyrical | Dhun Song | Saiyaara | Ahaan Panday, Aneet Padda | Mithoon | Arijit Singh":              "Dhun Saiyaara",
		"KK | Zara Sa - Audio Lyrical | Emraan Hashmi | Sonal Chauhan | Pritam | Sayeed Quadri | Jannat": "KK Zara Sa",
	}
	for in, want := range cases {
		if got := saavnCleanTitle(in); got != want {
			t.Errorf("saavnCleanTitle(%q) = %q, want %q", in, got, want)
		}
	}
}
