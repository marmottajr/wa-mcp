package process

import (
	"testing"

	"wa-mcp/internal/wa"
)

const (
	pessoa    = "1555922222222@s.whatsapp.net"
	pessoaLID = "33333333@lid"
)

func snap(es ...wa.ContactEntry) wa.ContactsSnapshot {
	return wa.ContactsSnapshot{TakenNS: 1, Contacts: es}
}

func (e *env) display(jid string) string {
	return e.one(`SELECT COALESCE(i.display_name,'') FROM jids j JOIN identities i ON i.id=j.identity_id WHERE j.jid=?`, jid)
}

func (e *env) names(jid, source string) string {
	return e.one(`SELECT COALESCE(group_concat(cn.name,'|'),'') FROM jids j JOIN contact_names cn ON cn.identity_id=j.identity_id WHERE j.jid=? AND cn.source=?`, jid, source)
}

func TestDisplayNamePrecedence(t *testing.T) {
	e := newEnv(t, Options{})
	e.raw("other:push_name", wa.OtherInfo{Kind: "push_name", JID: pessoa, Name: "Push Exemplo"})
	e.run()
	if d := e.display(pessoa); d != "Push Exemplo" {
		t.Fatalf("só push name: %q", d)
	}
	// nome comercial vence o push name
	e.raw("other:ContactsSnapshot", snap(wa.ContactEntry{JID: pessoa, BusinessName: "Loja Exemplo"}))
	e.run()
	if d := e.display(pessoa); d != "Loja Exemplo" {
		t.Fatalf("comercial > push: %q", d)
	}
	// agenda vence tudo; os outros nomes ficam na lista
	e.raw("other:Contact", wa.OtherInfo{Kind: "contact", JID: pessoa, Name: "Contacto Exemplo"})
	e.run()
	if d := e.display(pessoa); d != "Contacto Exemplo" {
		t.Fatalf("agenda > resto: %q", d)
	}
	if e.names(pessoa, "push_name") != "Push Exemplo" || e.names(pessoa, "verified_business") != "Loja Exemplo" || e.names(pessoa, "address_book") != "Contacto Exemplo" {
		t.Fatal("a lista de nomes deve manter todas as fontes")
	}
	// um push name novo, depois, não destrona a agenda
	e.raw("other:push_name", wa.OtherInfo{Kind: "push_name", JID: pessoa, Name: "Outro Push"})
	e.run()
	if d := e.display(pessoa); d != "Contacto Exemplo" {
		t.Fatalf("push name tardio destronou a agenda: %q", d)
	}
}

func TestAgendaRenameAndRemoval(t *testing.T) {
	e := newEnv(t, Options{})
	e.raw("other:push_name", wa.OtherInfo{Kind: "push_name", JID: pessoa, Name: "Push Exemplo"})
	e.raw("other:Contact", wa.OtherInfo{Kind: "contact", JID: pessoa, Name: "Contacto A"})
	e.run()
	if e.display(pessoa) != "Contacto A" {
		t.Fatal("agenda A")
	}
	e.raw("other:Contact", wa.OtherInfo{Kind: "contact", JID: pessoa, Name: "Contacto B"}) // renomeado
	e.run()
	if e.display(pessoa) != "Contacto B" || e.names(pessoa, "address_book") != "Contacto B" {
		t.Fatalf("renomear: %q / %q", e.display(pessoa), e.names(pessoa, "address_book"))
	}
	e.raw("other:Contact", wa.OtherInfo{Kind: "contact", JID: pessoa, Removed: true}) // apagado da agenda
	e.run()
	if e.names(pessoa, "address_book") != "" {
		t.Fatal("remoção deve apagar o nome da agenda")
	}
	if e.display(pessoa) != "Push Exemplo" {
		t.Fatalf("depois de remover volta ao push name: %q", e.display(pessoa))
	}
	// remover quem nunca existiu não cria nada
	e.raw("other:Contact", wa.OtherInfo{Kind: "contact", JID: "1555933333333@s.whatsapp.net", Removed: true})
	e.run()
	if n := e.one(`SELECT count(*) FROM jids WHERE jid='1555933333333@s.whatsapp.net'`); n != "0" {
		t.Fatal("remoção criou identidade")
	}
	// snapshot com agenda vazia também remove
	e.raw("other:Contact", wa.OtherInfo{Kind: "contact", JID: pessoa, Name: "Contacto C"})
	e.run()
	e.raw("other:ContactsSnapshot", snap(wa.ContactEntry{JID: pessoa, PushName: "Push Exemplo"}))
	e.run()
	if e.names(pessoa, "address_book") != "" || e.display(pessoa) != "Push Exemplo" {
		t.Fatal("snapshot sem agenda deve remover o nome")
	}
}

func TestAgendaNameAppliesToLIDAndPN(t *testing.T) {
	e := newEnv(t, Options{})
	// mensagem de um LID ainda sem mapeamento
	e.raw("message", msg(pessoaLID, pessoaLID, "L1", "olá", t0, false))
	e.run()
	if e.one(`SELECT count(*) FROM jids WHERE jid=?`, pessoaLID) != "1" {
		t.Fatal("LID devia existir")
	}
	// o contacto chega pela forma LID, com o PN como alternativo
	e.raw("other:Contact", wa.OtherInfo{Kind: "contact", JID: pessoaLID, AltJID: pessoa, Name: "Contacto Exemplo"})
	e.run()
	if e.display(pessoa) != "Contacto Exemplo" || e.display(pessoaLID) != "Contacto Exemplo" {
		t.Fatalf("nome deve valer para as duas formas: %q / %q", e.display(pessoa), e.display(pessoaLID))
	}
	if e.one(`SELECT count(DISTINCT identity_id) FROM jids WHERE jid IN (?,?)`, pessoa, pessoaLID) != "1" {
		t.Fatal("LID e PN devem ser a mesma identidade")
	}
	// o remetente da mensagem passa a ter o nome da agenda no índice de pesquisa
	if n := e.one(`SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'sender_name:Exemplo'`); n != "1" {
		t.Fatalf("FTS devia refletir o nome da agenda (sender_name): %s", n)
	}
	// snapshot: a forma PN vem vazia e a LID com nome → o nome mantém-se (mesma identidade)
	e.raw("other:ContactsSnapshot", snap(
		wa.ContactEntry{JID: pessoa, AltJID: pessoaLID},
		wa.ContactEntry{JID: pessoaLID, AltJID: pessoa, AgendaName: "Contacto Exemplo"}))
	e.run()
	if e.display(pessoa) != "Contacto Exemplo" {
		t.Fatalf("forma vazia não pode apagar o nome da outra: %q", e.display(pessoa))
	}
}

func TestSnapshotMappingMergesAndDMChatName(t *testing.T) {
	e := newEnv(t, Options{})
	e.raw("message", msg(pessoaLID, pessoaLID, "L1", "olá", t0, false))
	e.run()
	// o mapeamento só vem no snapshot da biblioteca (com o nome da agenda no PN)
	e.raw("other:ContactsSnapshot", snap(wa.ContactEntry{JID: pessoa, AltJID: pessoaLID, AgendaName: "Contacto Exemplo"}))
	e.run()
	if e.display(pessoaLID) != "Contacto Exemplo" {
		t.Fatalf("LID mapeado via snapshot: %q", e.display(pessoaLID))
	}
	if n := e.one(`SELECT count(*) FROM lid_pn_map WHERE lid_jid=? AND pn_jid=?`, pessoaLID, pessoa); n != "1" {
		t.Fatal("mapeamento em falta")
	}
	// o nome do chat DM (FTS chat_name) acompanha a agenda
	if n := e.one(`SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'chat_name:Exemplo'`); n != "1" {
		t.Fatalf("chat_name do DM no FTS: %s", n)
	}
}

func TestAgendaUpdatesApplyInOrder(t *testing.T) {
	e := newEnv(t, Options{})
	e.raw("other:push_name", wa.OtherInfo{Kind: "push_name", JID: pessoa, Name: "Push Exemplo"})
	e.raw("other:ContactsSnapshot", snap(wa.ContactEntry{JID: pessoa, AgendaName: "Contacto A"}))
	e.raw("other:Contact", wa.OtherInfo{Kind: "contact", JID: pessoa, Name: "Contacto B"})
	e.run()
	a := e.display(pessoa)
	if a != "Contacto B" {
		t.Fatalf("estado final: %q", a)
	}
}
