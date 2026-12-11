package health

import "strings"

// The words the user reads. One short line each: the reason, then the one
// thing to do. {support} is the person the user calls, from assistant.json.
// Wording owner: the product's copy reviewer; Slovak is a draft until reviewed.

var titles = map[string]string{
	"en": "Mail assistant",
	"sk": "Mailový asistent",
}

var messages = map[string]map[string]string{
	"en": {
		"ok":                        "The assistant is working.",
		"fixed":                     "The assistant is connected again. Press Regenerate to try your message again.",
		"no_internet":               "The assistant cannot answer because this Mac is not on the internet. Check the Wi-Fi.",
		"proxy_not_running":         "The assistant's secure connection is not running. Restart the Mac. If that does not help, call {support}.",
		"backend_unreachable":       "The assistant cannot reach its AI service. Restart the Mac. If that does not help, call {support}.",
		"key_rejected":              "The AI service did not accept this Mac's access key. Call {support}.",
		"no_credit":                 "The AI service account is out of credit or over its limit. Call {support}.",
		"rate_limited":              "The AI service is busy for this account. Wait a few minutes and try again.",
		"model_missing":             "The assistant is set to an AI model the service no longer offers. Call {support}.",
		"service_outage":            "The AI service is down right now, not your Mac. Try again in an hour. If it lasts, call {support}.",
		"secure_connection_blocked": "This network is blocking the assistant's secure connection, or the Mac's date and time are wrong. Check the date and time, or try another Wi-Fi. If that does not help, call {support}.",
	},
	"sk": {
		"ok":                        "Asistent funguje.",
		"fixed":                     "Asistent je znova pripojený. Kliknite na Regenerate a skúste správu znova.",
		"no_internet":               "Asistent nemôže odpovedať, lebo Mac nie je pripojený na internet. Skontrolujte Wi-Fi.",
		"proxy_not_running":         "Zabezpečené spojenie asistenta nebeží. Reštartujte Mac. Ak to nepomôže, zavolajte {support}.",
		"backend_unreachable":       "Asistent sa nevie spojiť so svojou AI službou. Reštartujte Mac. Ak to nepomôže, zavolajte {support}.",
		"key_rejected":              "AI služba neprijala prístupový kľúč tohto Macu. Zavolajte {support}.",
		"no_credit":                 "Na účte AI služby došiel kredit alebo bol prekročený limit. Zavolajte {support}.",
		"rate_limited":              "AI služba je pre tento účet práve preťažená. Počkajte pár minút a skúste to znova.",
		"model_missing":             "Asistent používa AI model, ktorý služba už neponúka. Zavolajte {support}.",
		"service_outage":            "AI služba momentálne nefunguje, chyba nie je vo vašom Macu. Skúste to o hodinu. Ak to potrvá, zavolajte {support}.",
		"secure_connection_blocked": "Táto sieť blokuje zabezpečené spojenie asistenta, alebo má Mac nesprávny dátum a čas. Skontrolujte dátum a čas, alebo skúste inú Wi-Fi. Ak to nepomôže, zavolajte {support}.",
	},
}

var defaultSupport = map[string]string{
	"en": "your support contact",
	"sk": "podporu",
}

func lang(l string) string {
	l = strings.ToLower(strings.TrimSpace(l))
	if i := strings.IndexAny(l, "-_"); i > 0 {
		l = l[:i]
	}
	if _, ok := messages[l]; ok {
		return l
	}
	return "en"
}

// Title is the notification title in the user's language.
func Title(language string) string { return titles[lang(language)] }

// Message is the line the user reads for a cause. fixed picks the "connected
// again" line for a working result that followed a failure.
func Message(language string, c Cause, fixed bool, support string) string {
	l := lang(language)
	key := string(c)
	if c == CauseOK && fixed {
		key = "fixed"
	}
	m, ok := messages[l][key]
	if !ok {
		m = messages[l]["backend_unreachable"]
	}
	if strings.TrimSpace(support) == "" {
		support = defaultSupport[l]
	}
	return strings.ReplaceAll(m, "{support}", support)
}
