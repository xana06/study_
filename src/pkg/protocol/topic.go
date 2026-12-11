package protocol

import "strings"

// Tópico de publicação: exatamente regiao/estacao/metrica, sem '*'.
func ValidTopic(t string) bool {
	parts := strings.Split(t, "/")
	if len(parts) != 3 || len(t) > 255 {
		return false
	}
	for _, p := range parts {
		if p == "" || strings.ContainsAny(p, "*# \t") {
			return false
		}
	}
	return true
}

// Filtro (secção 3.4): tópico completo, "regiao/estacao/*" ou "regiao/*".
func ValidFilter(f string) bool {
	if len(f) > 255 {
		return false
	}
	if ValidTopic(f) {
		return true
	}
	prefix, ok := strings.CutSuffix(f, "/*")
	if !ok {
		return false
	}
	parts := strings.Split(prefix, "/")
	if len(parts) < 1 || len(parts) > 2 {
		return false
	}
	for _, p := range parts {
		if p == "" || strings.ContainsAny(p, "*# \t") {
			return false
		}
	}
	return true
}

// TopicMatches assume filtro e tópico válidos. Como a profundidade é fixa,
// "north/*" nunca corresponde a "north": só a tópicos com o prefixo "north/".
func TopicMatches(filter, topic string) bool {
	if prefix, ok := strings.CutSuffix(filter, "*"); ok {
		return strings.HasPrefix(topic, prefix) // prefix termina em '/'
	}
	return filter == topic
}
