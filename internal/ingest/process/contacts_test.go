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
		t.Fatalf("push name only: %q", d)
	}
	// business name beats the push name
	e.raw("other:ContactsSnapshot", snap(wa.ContactEntry{JID: pessoa, BusinessName: "Loja Exemplo"}))
	e.run()
	if d := e.display(pessoa); d != "Loja Exemplo" {
		t.Fatalf("business > push: %q", d)
	}
	// address book beats everything; the other names stay in the list
	e.raw("other:Contact", wa.OtherInfo{Kind: "contact", JID: pessoa, Name: "Contacto Exemplo"})
	e.run()
	if d := e.display(pessoa); d != "Contacto Exemplo" {
		t.Fatalf("address book > rest: %q", d)
	}
	if e.names(pessoa, "push_name") != "Push Exemplo" || e.names(pessoa, "verified_business") != "Loja Exemplo" || e.names(pessoa, "address_book") != "Contacto Exemplo" {
		t.Fatal("the names list must keep all sources")
	}
	// a new push name, afterwards, does not dethrone the address book
	e.raw("other:push_name", wa.OtherInfo{Kind: "push_name", JID: pessoa, Name: "Outro Push"})
	e.run()
	if d := e.display(pessoa); d != "Contacto Exemplo" {
		t.Fatalf("late push name displaced the address book: %q", d)
	}
}

func TestAgendaRenameAndRemoval(t *testing.T) {
	e := newEnv(t, Options{})
	e.raw("other:push_name", wa.OtherInfo{Kind: "push_name", JID: pessoa, Name: "Push Exemplo"})
	e.raw("other:Contact", wa.OtherInfo{Kind: "contact", JID: pessoa, Name: "Contacto A"})
	e.run()
	if e.display(pessoa) != "Contacto A" {
		t.Fatal("address book A")
	}
	e.raw("other:Contact", wa.OtherInfo{Kind: "contact", JID: pessoa, Name: "Contacto B"}) // renamed
	e.run()
	if e.display(pessoa) != "Contacto B" || e.names(pessoa, "address_book") != "Contacto B" {
		t.Fatalf("rename: %q / %q", e.display(pessoa), e.names(pessoa, "address_book"))
	}
	e.raw("other:Contact", wa.OtherInfo{Kind: "contact", JID: pessoa, Removed: true}) // deleted from the address book
	e.run()
	if e.names(pessoa, "address_book") != "" {
		t.Fatal("removal must delete the address book name")
	}
	if e.display(pessoa) != "Push Exemplo" {
		t.Fatalf("after removal it falls back to the push name: %q", e.display(pessoa))
	}
	// removing someone who never existed creates nothing
	e.raw("other:Contact", wa.OtherInfo{Kind: "contact", JID: "1555933333333@s.whatsapp.net", Removed: true})
	e.run()
	if n := e.one(`SELECT count(*) FROM jids WHERE jid='1555933333333@s.whatsapp.net'`); n != "0" {
		t.Fatal("removal created an identity")
	}
	// a snapshot with an empty address book also removes
	e.raw("other:Contact", wa.OtherInfo{Kind: "contact", JID: pessoa, Name: "Contacto C"})
	e.run()
	e.raw("other:ContactsSnapshot", snap(wa.ContactEntry{JID: pessoa, PushName: "Push Exemplo"}))
	e.run()
	if e.names(pessoa, "address_book") != "" || e.display(pessoa) != "Push Exemplo" {
		t.Fatal("snapshot without address book must remove the name")
	}
}

func TestAgendaNameAppliesToLIDAndPN(t *testing.T) {
	e := newEnv(t, Options{})
	// message from a LID not yet mapped
	e.raw("message", msg(pessoaLID, pessoaLID, "L1", "olá", t0, false))
	e.run()
	if e.one(`SELECT count(*) FROM jids WHERE jid=?`, pessoaLID) != "1" {
		t.Fatal("LID should exist")
	}
	// the contact arrives in LID form, with the PN as the alternate
	e.raw("other:Contact", wa.OtherInfo{Kind: "contact", JID: pessoaLID, AltJID: pessoa, Name: "Contacto Exemplo"})
	e.run()
	if e.display(pessoa) != "Contacto Exemplo" || e.display(pessoaLID) != "Contacto Exemplo" {
		t.Fatalf("name must apply to both forms: %q / %q", e.display(pessoa), e.display(pessoaLID))
	}
	if e.one(`SELECT count(DISTINCT identity_id) FROM jids WHERE jid IN (?,?)`, pessoa, pessoaLID) != "1" {
		t.Fatal("LID and PN must be the same identity")
	}
	// the message sender now has the address-book name in the search index
	if n := e.one(`SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'sender_name:Exemplo'`); n != "1" {
		t.Fatalf("FTS should reflect the address book name (sender_name): %s", n)
	}
	// snapshot: the PN form comes empty and the LID one with a name → the name is kept (same identity)
	e.raw("other:ContactsSnapshot", snap(
		wa.ContactEntry{JID: pessoa, AltJID: pessoaLID},
		wa.ContactEntry{JID: pessoaLID, AltJID: pessoa, AgendaName: "Contacto Exemplo"}))
	e.run()
	if e.display(pessoa) != "Contacto Exemplo" {
		t.Fatalf("empty form must not erase the other one's name: %q", e.display(pessoa))
	}
}

func TestSnapshotMappingMergesAndDMChatName(t *testing.T) {
	e := newEnv(t, Options{})
	e.raw("message", msg(pessoaLID, pessoaLID, "L1", "olá", t0, false))
	e.run()
	// the mapping only comes in the library snapshot (with the address-book name on the PN)
	e.raw("other:ContactsSnapshot", snap(wa.ContactEntry{JID: pessoa, AltJID: pessoaLID, AgendaName: "Contacto Exemplo"}))
	e.run()
	if e.display(pessoaLID) != "Contacto Exemplo" {
		t.Fatalf("LID mapped via snapshot: %q", e.display(pessoaLID))
	}
	if n := e.one(`SELECT count(*) FROM lid_pn_map WHERE lid_jid=? AND pn_jid=?`, pessoaLID, pessoa); n != "1" {
		t.Fatal("mapping missing")
	}
	// the DM chat name (FTS chat_name) follows the address book
	if n := e.one(`SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'chat_name:Exemplo'`); n != "1" {
		t.Fatalf("DM chat_name in FTS: %s", n)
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
		t.Fatalf("final state: %q", a)
	}
}
