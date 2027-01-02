package ipp

import "encoding/binary"

// Attribute is one IPP attribute: a value tag, a name and one or more values.
// Values are stored as raw bytes exactly as they appear on the wire. A
// collection value holds the opaque bytes that follow the begCollection
// value-length field, including nested member attributes and the
// endCollection trailer, so it can be written back unchanged. A
// language-tagged value holds the raw language and text length fields.
//
// Tag is the tag of the first value. ValueTags optionally records the tag of
// each value in Values: RFC 8011 section 5.1 lets one multi-valued attribute
// mix its defined syntaxes, for example a keyword followed by a name. When
// ValueTags is nil, or shorter than Values, values without an entry use Tag.
type Attribute struct {
	Tag       ValueTag
	Name      string
	Values    [][]byte
	ValueTags []ValueTag
}

// tagAt returns the value tag of value i.
func (a *Attribute) tagAt(i int) ValueTag {
	if a != nil && i < len(a.ValueTags) {
		return a.ValueTags[i]
	}
	if a == nil {
		return 0
	}
	return a.Tag
}

// Raw returns the first value exactly as stored on the wire.
func (a *Attribute) Raw() []byte {
	if a == nil || len(a.Values) == 0 {
		return nil
	}
	return a.Values[0]
}

// RawValues returns all values exactly as stored on the wire.
func (a *Attribute) RawValues() [][]byte {
	if a == nil {
		return nil
	}
	return a.Values
}

// OutOfBand reports whether the attribute uses an out-of-band value tag.
func (a *Attribute) OutOfBand() bool {
	return a != nil && a.Tag.IsOutOfBand()
}

// StringValue returns the first value whose tag is string-like (text, name,
// keyword, uri, uriScheme, charset, naturalLanguage, mimeMediaType or
// memberAttrName) as a string. For language-tagged values it returns the
// text part. Values of other tags are skipped.
func (a *Attribute) StringValue() (string, bool) {
	if a == nil {
		return "", false
	}
	for i, v := range a.Values {
		if t := a.tagAt(i); isStringTag(t) {
			return stringValue(t, v)
		}
	}
	return "", false
}

// Text returns the first value whose tag is text or name, with or without a
// language. For language-tagged values it returns the text part. Values of
// other tags are skipped.
func (a *Attribute) Text() (string, bool) {
	if a == nil {
		return "", false
	}
	for i, v := range a.Values {
		switch a.tagAt(i) {
		case TagTextWithoutLanguage, TagNameWithoutLanguage:
			return string(v), true
		case TagTextWithLanguage, TagNameWithLanguage:
			return languageText(v)
		}
	}
	return "", false
}

// Keyword returns the first value tagged keyword.
func (a *Attribute) Keyword() (string, bool) { return a.stringOf(TagKeyword) }

// URI returns the first value tagged uri.
func (a *Attribute) URI() (string, bool) { return a.stringOf(TagURI) }

// URIScheme returns the first value tagged uriScheme.
func (a *Attribute) URIScheme() (string, bool) { return a.stringOf(TagURIScheme) }

// MimeMediaType returns the first value tagged mimeMediaType.
func (a *Attribute) MimeMediaType() (string, bool) { return a.stringOf(TagMimeMediaType) }

// Charset returns the first value tagged charset.
func (a *Attribute) Charset() (string, bool) { return a.stringOf(TagCharset) }

func (a *Attribute) stringOf(tag ValueTag) (string, bool) {
	if a == nil {
		return "", false
	}
	for i, v := range a.Values {
		if a.tagAt(i) == tag {
			return string(v), true
		}
	}
	return "", false
}

// Int returns the first value tagged integer if it is a four-byte big-endian
// signed integer. Values of other tags are skipped.
func (a *Attribute) Int() (int, bool) { return a.intOf(TagInteger) }

// Enum returns the first value tagged enum if it is a four-byte big-endian
// signed integer. Values of other tags are skipped.
func (a *Attribute) Enum() (int, bool) { return a.intOf(TagEnum) }

func (a *Attribute) intOf(tag ValueTag) (int, bool) {
	if a == nil {
		return 0, false
	}
	for i, v := range a.Values {
		if a.tagAt(i) != tag {
			continue
		}
		if len(v) != 4 {
			return 0, false
		}
		return int(int32(binary.BigEndian.Uint32(v))), true
	}
	return 0, false
}

// Bool returns the first value tagged boolean if it is a single byte of 0 or
// 1. Values of other tags are skipped.
func (a *Attribute) Bool() (bool, bool) {
	if a == nil {
		return false, false
	}
	for i, v := range a.Values {
		if a.tagAt(i) == TagBoolean {
			return boolValue(v)
		}
	}
	return false, false
}

// Bytes returns the first value tagged octetString. Values of other tags are
// skipped.
func (a *Attribute) Bytes() ([]byte, bool) {
	if a == nil {
		return nil, false
	}
	for i, v := range a.Values {
		if a.tagAt(i) == TagOctetString {
			return v, true
		}
	}
	return nil, false
}

// Strings returns every string-like value as a string, skipping values of
// other tags. It returns false if no value is string-like or if a string-like
// value cannot be decoded.
func (a *Attribute) Strings() ([]string, bool) {
	if a == nil {
		return nil, false
	}
	var out []string
	for i, v := range a.Values {
		t := a.tagAt(i)
		if !isStringTag(t) {
			continue
		}
		s, ok := stringValue(t, v)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// Ints returns every value tagged integer as an int, skipping values of other
// tags. It returns false if no value is tagged integer or if an integer value
// is not a four-byte big-endian signed integer.
func (a *Attribute) Ints() ([]int, bool) { return a.intsOf(TagInteger) }

// Enums returns every value tagged enum as an int, skipping values of other
// tags. It returns false if no value is tagged enum or if an enum value is
// not a four-byte big-endian signed integer.
func (a *Attribute) Enums() ([]int, bool) { return a.intsOf(TagEnum) }

func (a *Attribute) intsOf(tag ValueTag) ([]int, bool) {
	if a == nil {
		return nil, false
	}
	var out []int
	for i, v := range a.Values {
		if a.tagAt(i) != tag {
			continue
		}
		if len(v) != 4 {
			return nil, false
		}
		out = append(out, int(int32(binary.BigEndian.Uint32(v))))
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// Bools returns every value tagged boolean as a bool, skipping values of
// other tags. It returns false if no value is tagged boolean or if a boolean
// value is not a single byte of 0 or 1.
func (a *Attribute) Bools() ([]bool, bool) {
	if a == nil {
		return nil, false
	}
	var out []bool
	for i, v := range a.Values {
		if a.tagAt(i) != TagBoolean {
			continue
		}
		b, ok := boolValue(v)
		if !ok {
			return nil, false
		}
		out = append(out, b)
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func isStringTag(tag ValueTag) bool {
	switch tag {
	case TagTextWithoutLanguage, TagNameWithoutLanguage, TagKeyword, TagURI,
		TagURIScheme, TagCharset, TagNaturalLanguage, TagMimeMediaType,
		TagMemberAttrName, TagTextWithLanguage, TagNameWithLanguage:
		return true
	}
	return false
}

func stringValue(tag ValueTag, v []byte) (string, bool) {
	switch tag {
	case TagTextWithoutLanguage, TagNameWithoutLanguage, TagKeyword, TagURI,
		TagURIScheme, TagCharset, TagNaturalLanguage, TagMimeMediaType,
		TagMemberAttrName:
		return string(v), true
	case TagTextWithLanguage, TagNameWithLanguage:
		return languageText(v)
	}
	return "", false
}

func boolValue(v []byte) (bool, bool) {
	if len(v) != 1 {
		return false, false
	}
	switch v[0] {
	case 0:
		return false, true
	case 1:
		return true, true
	}
	return false, false
}

// languageText extracts the text part of a textWithLanguage or
// nameWithLanguage value: a 2-byte language length, the language, a 2-byte
// text length and the text. A value whose lengths do not add up to its size
// is rejected.
func languageText(v []byte) (string, bool) {
	if len(v) < 4 {
		return "", false
	}
	langLen := int(binary.BigEndian.Uint16(v[0:2]))
	if langLen > len(v)-4 {
		return "", false
	}
	textOff := 2 + langLen
	textLen := int(binary.BigEndian.Uint16(v[textOff : textOff+2]))
	if textLen != len(v)-textOff-2 {
		return "", false
	}
	return string(v[textOff+2 : textOff+2+textLen]), true
}

// Group is one attribute group: a delimiter tag and its attributes.
type Group struct {
	Tag        DelimiterTag
	Attributes []Attribute
}

// Get returns the first attribute with the given name, or nil if the group
// has no such attribute.
func (g *Group) Get(name string) *Attribute {
	if g == nil {
		return nil
	}
	for i := range g.Attributes {
		if g.Attributes[i].Name == name {
			return &g.Attributes[i]
		}
	}
	return nil
}

// Has reports whether the group has an attribute with the given name.
func (g *Group) Has(name string) bool {
	return g.Get(name) != nil
}

// StringValue returns the named attribute's first value as a string.
func (g *Group) StringValue(name string) (string, bool) { return g.Get(name).StringValue() }

// Text returns the named attribute's first value as text.
func (g *Group) Text(name string) (string, bool) { return g.Get(name).Text() }

// Keyword returns the named attribute's first value as a keyword.
func (g *Group) Keyword(name string) (string, bool) { return g.Get(name).Keyword() }

// URI returns the named attribute's first value as a uri.
func (g *Group) URI(name string) (string, bool) { return g.Get(name).URI() }

// URIScheme returns the named attribute's first value as a uriScheme.
func (g *Group) URIScheme(name string) (string, bool) { return g.Get(name).URIScheme() }

// MimeMediaType returns the named attribute's first value as a mimeMediaType.
func (g *Group) MimeMediaType(name string) (string, bool) {
	return g.Get(name).MimeMediaType()
}

// Charset returns the named attribute's first value as a charset.
func (g *Group) Charset(name string) (string, bool) { return g.Get(name).Charset() }

// Int returns the named attribute's first value as an integer.
func (g *Group) Int(name string) (int, bool) { return g.Get(name).Int() }

// Enum returns the named attribute's first value as an enum.
func (g *Group) Enum(name string) (int, bool) { return g.Get(name).Enum() }

// Bool returns the named attribute's first value as a boolean.
func (g *Group) Bool(name string) (bool, bool) { return g.Get(name).Bool() }

// Bytes returns the named attribute's first value as raw octetString bytes.
func (g *Group) Bytes(name string) ([]byte, bool) { return g.Get(name).Bytes() }

// Strings returns the named attribute's values as strings.
func (g *Group) Strings(name string) ([]string, bool) { return g.Get(name).Strings() }

// Ints returns the named attribute's values as integers.
func (g *Group) Ints(name string) ([]int, bool) { return g.Get(name).Ints() }

// Bools returns the named attribute's values as booleans.
func (g *Group) Bools(name string) ([]bool, bool) { return g.Get(name).Bools() }
