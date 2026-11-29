package emaildoc

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/znasllc-io/memql/component/compose"
)

// package.go -- an organization's emails as files in a product repository.
//
// The files sit under email/ (the tree ReadPackageEmail is given is rooted
// there):
//
//	brand.json                     the brand kit
//	brand/<picture>                its pictures
//	templates/<slug>.email.json    one template each, plus a top-level "name"
//	                               and, optionally, its "purpose"
//	templates/<slug>/<picture>     that template's pictures
//
// A picture in a file is file:<path>, a path relative to email/. Reading
// inlines each one as an embedded picture, so the document a package yields is
// the document the rest of the engine already knows. Writing is the reverse.
// The content hash is the sha256 of the canonical JSON with every picture
// inlined (and, for a template, its name and the purpose it names), so a
// changed picture is a change, and so is a changed purpose.
//
// A template's purpose (owner's decision 2026-11-28) is the one a campaigns
// template has: marketing or transactional. A file that names none is a file
// as it was before a file could name one: the same canonical bytes, the same
// hash, and a template that keeps whatever purpose it has. The purpose comes
// right after the name in the canonical bytes, so naming one changes the hash.

// Limits of a package.
const (
	// MaxPackageTemplates is the most templates one package carries.
	MaxPackageTemplates = 200
	// MaxPackageImages is the most pictures one template file may name.
	MaxPackageImages = MaxImages
	maxSlugLength    = 80
	maxNameLength    = 200
	maxProblems      = 50
	templateSuffix   = ".email.json"
)

// The purposes a template file may name, a campaigns template's two.
const (
	PurposeMarketing     = "marketing"
	PurposeTransactional = "transactional"
)

// errPurpose is a file's "purpose" that is not one of the two.
const errPurpose = `The "purpose" must be "marketing" or "transactional".`

var slugPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// PackageTemplate is one valid template file. JSON is the canonical document
// with its pictures inlined, the top-level "name" first and the "purpose" after
// it when the file names one; Hash is its sha256. Purpose is PurposeMarketing,
// PurposeTransactional, or empty when the file names none.
type PackageTemplate struct {
	Path, Slug, Name string
	Purpose          string
	Document         Document
	JSON             []byte
	Hash             string
}

// validFilePurpose says whether a file may name purpose: one of the two, or
// none.
func validFilePurpose(purpose string) bool {
	return purpose == "" || purpose == PurposeMarketing || purpose == PurposeTransactional
}

// PackageKit is a valid brand.json. JSON is the canonical kit with its
// pictures inlined; Hash is its sha256.
type PackageKit struct {
	Kit  BrandKit
	JSON []byte
	Hash string
}

// PackageProblem is one sentence about one file, which is left out.
type PackageProblem struct{ Path, Message string }

// PackagePicture is a file to write, with its path relative to email/.
type PackagePicture struct {
	Path  string
	Bytes []byte
}

// ReadPackageEmail reads the email/ tree. An invalid file becomes a problem and
// is left out; err is only for a tree that cannot be read. Templates come in
// path order.
//
// The tree must be a tree of plain files. A link anywhere on the way to a file,
// a directory link included, is refused as a problem, as far as the fs.FS can
// say (a directory entry's type is read for every component, which os.DirFS and
// fstest.MapFS both report). At most maxProblems problems are returned; the
// files past them are not read and one more problem counts them.
func ReadPackageEmail(tree fs.FS) (templates []PackageTemplate, kit *PackageKit, problems []PackageProblem, err error) {
	skipped := 0
	report := func(p PackageProblem) {
		if len(problems) < maxProblems {
			problems = append(problems, p)
		} else {
			skipped++
		}
	}
	var files []string
	if pathLinked(tree, "templates") {
		report(PackageProblem{"templates", "The templates folder is a link; use a plain folder."})
	} else {
		entries, err := fs.ReadDir(tree, "templates")
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, nil, err
		}
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), templateSuffix) {
				files = append(files, entry.Name())
			}
		}
	}
	sort.Strings(files)
	for _, file := range files {
		filePath := "templates/" + file
		if len(problems) >= maxProblems {
			skipped++
			continue
		}
		if len(templates) >= MaxPackageTemplates {
			report(PackageProblem{filePath, fmt.Sprintf("A package carries at most %d templates; this one is left out.", MaxPackageTemplates)})
			continue
		}
		slug := strings.TrimSuffix(file, templateSuffix)
		if len(slug) > maxSlugLength || !slugPattern.MatchString(slug) {
			report(PackageProblem{filePath, "The file name must be 1 to 80 lowercase letters, digits and dashes before .email.json."})
			continue
		}
		template, problem := readTemplate(tree, filePath, slug)
		if problem != "" {
			report(PackageProblem{filePath, problem})
			continue
		}
		templates = append(templates, template)
	}

	if _, err := fs.Stat(tree, "brand.json"); err == nil {
		k, problem := readKit(tree)
		if problem != "" {
			report(PackageProblem{"brand.json", problem})
		} else {
			kit = k
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil, err
	}
	if skipped > 0 {
		problems = append(problems, PackageProblem{"templates", fmt.Sprintf("and %d more files were skipped", skipped)})
	}
	return templates, kit, problems, nil
}

func readTemplate(tree fs.FS, filePath, slug string) (PackageTemplate, string) {
	data, fault := readRegular(tree, filePath, MaxBytes)
	if fault != nil {
		return PackageTemplate{}, "The file " + fault.Error() + "."
	}
	fields, problem := inlinePictures(tree, data, MaxPackageImages, MaxBytes)
	if problem != "" {
		return PackageTemplate{}, problem
	}
	rawName, ok := fields["name"]
	delete(fields, "name")
	name, isText := rawName.(string)
	switch {
	case !ok:
		return PackageTemplate{}, `The file needs a top-level "name", the template's name.`
	case !isText || strings.TrimSpace(name) == "" || utf8.RuneCountInString(name) > maxNameLength:
		return PackageTemplate{}, `The "name" must be text of 1 to 200 characters.`
	}
	// The purpose is optional. Named, it must be one of the two exactly: an
	// empty or misspelled one is not "none", because the file said something.
	var purpose string
	if rawPurpose, named := fields["purpose"]; named {
		delete(fields, "purpose")
		text, isText := rawPurpose.(string)
		if !isText || text == "" || !validFilePurpose(text) {
			return PackageTemplate{}, errPurpose
		}
		purpose = text
	}
	doc, err := Parse(encodeObject(fields))
	if err != nil {
		return PackageTemplate{}, err.Error()
	}
	canonical, err := doc.JSON()
	if err != nil {
		return PackageTemplate{}, err.Error()
	}
	if len(canonical) > MaxBytes {
		return PackageTemplate{}, ErrFileTooLarge.Error()
	}
	body := withHeader(name, purpose, canonical)
	return PackageTemplate{Path: filePath, Slug: slug, Name: name, Purpose: purpose, Document: doc, JSON: body, Hash: hashOf(body)}, ""
}

func readKit(tree fs.FS) (*PackageKit, string) {
	data, fault := readRegular(tree, "brand.json", MaxBytes)
	if fault != nil {
		return nil, "The file " + fault.Error() + "."
	}
	// ParseBrandKit bounds the kit's pictures itself (its slots are fixed, at
	// most eight social icons, and their total length stays under
	// MaxBytes-brandHeadroom); the same total is applied while reading so a
	// hostile file stops early.
	fields, problem := inlinePictures(tree, data, 0, MaxBytes-brandHeadroom)
	if problem != "" {
		return nil, problem
	}
	encoded := encodeObject(fields)
	if len(encoded) > MaxBytes {
		return nil, ErrFileTooLarge.Error()
	}
	kit, err := ParseBrandKit(encoded)
	if err != nil {
		return nil, err.Error()
	}
	canonical, err := kit.JSON()
	if err != nil {
		return nil, err.Error()
	}
	return &PackageKit{Kit: kit, JSON: canonical, Hash: hashOf(canonical)}, ""
}

// fault is why a file cannot be used, as the end of "The file ...".
type fault string

func (f fault) Error() string { return string(f) }

const (
	faultMissing  fault = "is not in the package"
	faultLink     fault = "is a link; use a plain file"
	faultNotFile  fault = "is not a file"
	faultTooLarge fault = "is larger than the limit"
	faultUnread   fault = "could not be read"
)

// readRegular reads a file that is not a link, on a path with no link in it,
// and is at most limit bytes. Any failure is a fault, never a reason to stop
// reading the package.
func readRegular(tree fs.FS, name string, limit int) ([]byte, error) {
	info, err := fs.Stat(tree, name)
	if err != nil {
		return nil, faultMissing
	}
	if pathLinked(tree, name) || info.Mode()&fs.ModeSymlink != 0 {
		return nil, faultLink
	}
	if !info.Mode().IsRegular() {
		return nil, faultNotFile
	}
	if info.Size() > int64(limit) {
		return nil, faultTooLarge
	}
	data, err := fs.ReadFile(tree, name)
	if err != nil {
		return nil, faultUnread
	}
	if len(data) > limit {
		return nil, faultTooLarge
	}
	return data, nil
}

// pathLinked reports whether any component of name is a symbolic link, by the
// type of its directory entry.
func pathLinked(tree fs.FS, name string) bool {
	parts := strings.Split(name, "/")
	for i := range parts {
		dir := "."
		if i > 0 {
			dir = strings.Join(parts[:i], "/")
		}
		entries, err := fs.ReadDir(tree, dir)
		if err != nil {
			return false
		}
		for _, e := range entries {
			if e.Name() == parts[i] {
				if e.Type()&fs.ModeSymlink != 0 {
					return true
				}
				break
			}
		}
	}
	return false
}

// inlinePictures decodes a file into an object and replaces every file:
// picture in it with the embedded picture. maxPictures bounds the distinct
// pictures (0 is no bound) and maxBytes the characters of all the embedded
// pictures together, counted as each is inlined, so a file that names one
// picture over and over stops early. The problem is a sentence.
func inlinePictures(tree fs.FS, data []byte, maxPictures, maxBytes int) (map[string]any, string) {
	if len(data) > MaxBytes {
		return nil, ErrFileTooLarge.Error()
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var root any
	if err := decoder.Decode(&root); err != nil {
		return nil, "The file is not valid JSON: " + err.Error()
	}
	if decoder.More() {
		return nil, "The file contains more than one JSON value."
	}
	fields, ok := root.(map[string]any)
	if !ok {
		return nil, "The file must be a JSON object."
	}
	in := &inliner{tree: tree, maxPictures: maxPictures, maxBytes: maxBytes, cache: map[string]string{}}
	if err := in.walk(fields); err != nil {
		var p pictureError
		if errors.As(err, &p) {
			return nil, string(p)
		}
		return nil, err.Error()
	}
	return fields, ""
}

// maxPictureRefs is the most picture references one file may hold.
const maxPictureRefs = 64

type pictureError string

func (e pictureError) Error() string { return string(e) }

type inliner struct {
	tree        fs.FS
	maxPictures int
	maxBytes    int
	cache       map[string]string // cleaned path -> embedded picture
	refs        int
	bytes       int
}

// pictureKeys are the members that hold a picture. The list is coupled to the
// json names of Document's blocks (src, links[].icon) and BrandKit's file
// (logo.src/onColour/wide, signature photo/name.src/picture, social[].icon); a
// new picture member there must be added here.
var pictureKeys = map[string]bool{"src": true, "icon": true, "onColour": true, "wide": true, "photo": true, "picture": true}

func (in *inliner) walk(v any) error {
	switch v := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if s, ok := v[k].(string); ok && pictureKeys[k] {
				inlined, err := in.resolve(s)
				if err != nil {
					return err
				}
				v[k] = inlined
				continue
			}
			if err := in.walk(v[k]); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range v {
			if err := in.walk(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// resolve turns a file: picture into an embedded one. Anything else is left
// for Parse to judge, except an artifact: reference, which a file may not hold.
func (in *inliner) resolve(ref string) (string, error) {
	if strings.HasPrefix(ref, "artifact:") {
		return "", pictureError(fmt.Sprintf("The picture %s is a Library reference, which means nothing on another cluster. Use a file: picture.", clip(ref, 60)))
	}
	name, ok := strings.CutPrefix(ref, "file:")
	if !ok {
		return ref, nil
	}
	if in.refs++; in.refs > maxPictureRefs {
		return "", pictureError(fmt.Sprintf("The file names more than %d pictures.", maxPictureRefs))
	}
	uri, cached := in.cache[name]
	if !cached {
		var err error
		if uri, err = in.load(ref, name); err != nil {
			return "", err
		}
		in.cache[name] = uri
		if in.maxPictures > 0 && len(in.cache) > in.maxPictures {
			return "", pictureError(fmt.Sprintf("A template may use at most %d pictures.", in.maxPictures))
		}
	}
	if in.bytes += len(uri); in.bytes > in.maxBytes {
		return "", pictureError(ErrFileTooLarge.Error())
	}
	return uri, nil
}

func (in *inliner) load(ref, name string) (string, error) {
	fail := func(why string) (string, error) {
		return "", pictureError(fmt.Sprintf("The picture %s %s.", clip(strings.Map(printable, ref), 80), why))
	}
	if name == "" || strings.ContainsAny(name, `\`) || strings.HasPrefix(name, "/") || strings.IndexFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 ||
		!fs.ValidPath(name) || path.Clean(name) != name {
		return fail("must be a path inside the email folder, without .. or a leading slash")
	}
	data, err := readRegular(in.tree, name, MaxImageBytes)
	if err != nil {
		if f, ok := err.(fault); ok && f == faultTooLarge {
			return fail("is larger than 1 MiB")
		}
		return fail(err.Error())
	}
	mime := http.DetectContentType(data)
	if mime != "image/png" && mime != "image/jpeg" && mime != "image/gif" {
		return fail("is not a PNG, JPEG or GIF")
	}
	if err := compose.EmailImageData(data, mime); err != nil {
		return fail("cannot be used: " + err.Error())
	}
	return embeddedURI(mime, data), nil
}

// printable maps a control character to a space, so a hostile name cannot
// reach a message as itself.
func printable(r rune) rune {
	if r < 0x20 || r == 0x7f {
		return ' '
	}
	return r
}

func embeddedURI(mime string, data []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
}

func hashOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func encodeObject(fields map[string]any) []byte {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(fields) // a decoded object always encodes
	return buf.Bytes()
}

// withName adds the top-level "name" as the first member of canonical document
// bytes, which begin with "{\n": a template file that names no purpose.
func withName(name string, canonical []byte) []byte {
	return withHeader(name, "", canonical)
}

// withHeader adds the top-level "name" as the first member of canonical
// document bytes, which begin with "{\n", and the "purpose" right after it when
// there is one. With none the bytes are exactly withName's were before a file
// could name a purpose, so such a file keeps its hash.
func withHeader(name, purpose string, canonical []byte) []byte {
	quote := func(text string) []byte {
		var buf bytes.Buffer
		encoder := json.NewEncoder(&buf)
		encoder.SetEscapeHTML(false)
		_ = encoder.Encode(text)
		return bytes.TrimRight(buf.Bytes(), "\n")
	}
	rest, _ := bytes.CutPrefix(canonical, []byte("{\n"))
	header := slices.Concat([]byte("{\n  \"name\": "), quote(name), []byte(",\n"))
	if purpose != "" {
		header = slices.Concat(header, []byte("  \"purpose\": "), quote(purpose), []byte(",\n"))
	}
	return slices.Concat(header, rest)
}

// ---- writing ----

// WritePackageTemplate writes a template as a package file. Every picture of
// the document becomes a file under templates/<slug>/, named
// <role>-<first 8 hex of its sha256>.<ext>, and its src becomes file:<path>.
// picture is given each artifact: or other non-embedded src and returns that
// picture's bytes and MIME type; embedded pictures are decoded here. purpose is
// written after the name, or not at all when empty. hash is what
// ReadPackageEmail computes from the files written.
func WritePackageTemplate(slug, name, purpose string, doc Document, picture func(src string) ([]byte, string, error)) (fileJSON []byte, pictures []PackagePicture, hash string, err error) {
	if len(slug) > maxSlugLength || !slugPattern.MatchString(slug) {
		return nil, nil, "", errors.New("the slug must be 1 to 80 lowercase letters, digits and dashes")
	}
	if strings.TrimSpace(name) == "" || utf8.RuneCountInString(name) > maxNameLength {
		return nil, nil, "", errors.New("the name must be 1 to 200 characters")
	}
	if !validFilePurpose(purpose) {
		return nil, nil, "", errors.New(`the purpose must be "marketing" or "transactional"`)
	}
	canonical, err := doc.JSON()
	if err != nil {
		return nil, nil, "", err
	}
	fileDoc, err := Parse(canonical) // a copy of its own
	if err != nil {
		return nil, nil, "", err
	}
	inlinedDoc, _ := Parse(canonical)
	fileSlots, inlinedSlots := documentPictures(&fileDoc), documentPictures(&inlinedDoc)
	sink := &pictureSink{dir: "templates/" + slug, resolve: picture, seen: map[string]bool{}}
	for i, slot := range fileSlots {
		inlined, file, err := sink.put(slot.role, *slot.src)
		if err != nil {
			return nil, nil, "", err
		}
		*slot.src, *inlinedSlots[i].src = file, inlined
	}
	if len(sink.uris) > MaxPackageImages {
		return nil, nil, "", fmt.Errorf("a template may use at most %d pictures", MaxPackageImages)
	}
	inlinedJSON, err := inlinedDoc.JSON()
	if err != nil {
		return nil, nil, "", err
	}
	if len(inlinedJSON) > MaxBytes {
		return nil, nil, "", ErrFileTooLarge
	}
	fileBytes, err := fileDoc.JSON()
	if err != nil {
		return nil, nil, "", err
	}
	return withHeader(name, purpose, fileBytes), sink.pictures, hashOf(withHeader(name, purpose, inlinedJSON)), nil
}

// WritePackageKit writes a brand kit as brand.json with its pictures under
// brand/, the same way. hash is what ReadPackageEmail computes from them.
func WritePackageKit(kit BrandKit) (fileJSON []byte, pictures []PackagePicture, hash string, err error) {
	fileKit, inlinedKit := cloneKit(kit), cloneKit(kit)
	fileSlots, inlinedSlots := kitPictures(&fileKit), kitPictures(&inlinedKit)
	sink := &pictureSink{dir: "brand", seen: map[string]bool{}}
	for i, slot := range fileSlots {
		inlined, file, err := sink.put(slot.role, *slot.src)
		if err != nil {
			return nil, nil, "", err
		}
		*slot.src, *inlinedSlots[i].src = file, inlined
	}
	inlinedJSON, err := inlinedKit.JSON()
	if err != nil {
		return nil, nil, "", err
	}
	if len(inlinedJSON) > MaxBytes {
		return nil, nil, "", ErrFileTooLarge
	}
	fileBytes, err := fileKit.JSON()
	if err != nil {
		return nil, nil, "", err
	}
	return fileBytes, sink.pictures, hashOf(inlinedJSON), nil
}

type pictureSlot struct {
	role string
	src  *string
}

// documentPictures lists the pictures of a document in document order, each
// with the role its file is named for: the block's id, or image-N, and
// icon-<network> for a social icon.
func documentPictures(d *Document) []pictureSlot {
	var slots []pictureSlot
	var visit func(blocks []Block)
	visit = func(blocks []Block) {
		for i := range blocks {
			b := &blocks[i]
			if b.Src != "" {
				slots = append(slots, pictureSlot{roleName(b.ID, fmt.Sprintf("image-%d", len(slots)+1)), &b.Src})
			}
			for j := range b.Links {
				if b.Links[j].Icon != "" {
					slots = append(slots, pictureSlot{roleName("icon-"+b.Links[j].Network, fmt.Sprintf("icon-%d", len(slots)+1)), &b.Links[j].Icon})
				}
			}
			visit(b.Blocks)
			for j := range b.Columns {
				visit(b.Columns[j].Blocks)
			}
		}
	}
	visit(d.Blocks)
	return slots
}

func kitPictures(k *BrandKit) []pictureSlot {
	var slots []pictureSlot
	add := func(role string, src *string) {
		if *src != "" {
			slots = append(slots, pictureSlot{role, src})
		}
	}
	add("logo", &k.Logo.Src)
	add("logo-on-colour", &k.Logo.OnColour)
	add("logo-wide", &k.Logo.Wide)
	if s := k.Signature; s != nil {
		add("signature-photo", &s.Photo)
		add("signature-name", &s.NameImage)
		add("signature", &s.Picture)
	}
	for i := range k.Social {
		add(roleName("icon-"+k.Social[i].Network, fmt.Sprintf("icon-%d", i+1)), &k.Social[i].Icon)
	}
	return slots
}

func cloneKit(k BrandKit) BrandKit {
	if k.Signature != nil {
		s := *k.Signature
		k.Signature = &s
	}
	k.Social = slices.Clone(k.Social)
	return k
}

var notRoleChars = regexp.MustCompile(`[^a-z0-9]+`)

// roleName makes a file-name part from s, or fallback when nothing is left.
func roleName(s, fallback string) string {
	s = strings.Trim(notRoleChars.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 40 {
		s = strings.Trim(s[:40], "-")
	}
	if s == "" {
		return fallback
	}
	return s
}

type pictureSink struct {
	dir      string
	resolve  func(src string) ([]byte, string, error)
	seen     map[string]bool
	uris     []string
	pictures []PackagePicture
}

// put reads a picture and returns the embedded form and the file: form,
// recording the file the first time its path comes up.
func (s *pictureSink) put(role, src string) (inlined, file string, err error) {
	if src == "" {
		return "", "", nil
	}
	var data []byte
	var mime string
	if rest, ok := strings.CutPrefix(src, "data:image/"); ok {
		format, payload, ok := strings.Cut(rest, ";base64,")
		if !ok {
			return "", "", fmt.Errorf("the picture %s is not a base64 picture", clip(src, 40))
		}
		if data, err = base64.StdEncoding.Strict().DecodeString(payload); err != nil {
			return "", "", fmt.Errorf("the picture for %s is not valid base64", role)
		}
		mime = "image/" + format
	} else {
		if s.resolve == nil {
			return "", "", fmt.Errorf("the picture %s cannot be read here", clip(src, 40))
		}
		if data, mime, err = s.resolve(src); err != nil {
			return "", "", fmt.Errorf("the picture %s: %w", clip(src, 40), err)
		}
	}
	if err := compose.EmailImageData(data, mime); err != nil {
		return "", "", fmt.Errorf("the picture for %s: %w", role, err)
	}
	ext := strings.TrimPrefix(mime, "image/")
	if ext == "jpeg" {
		ext = "jpg"
	}
	sum := sha256.Sum256(data)
	filePath := fmt.Sprintf("%s/%s-%s.%s", s.dir, role, hex.EncodeToString(sum[:])[:8], ext)
	if !s.seen[filePath] {
		s.seen[filePath] = true
		s.pictures = append(s.pictures, PackagePicture{Path: filePath, Bytes: data})
	}
	inlined = embeddedURI(mime, data)
	if !slices.Contains(s.uris, inlined) {
		s.uris = append(s.uris, inlined)
	}
	return inlined, "file:" + filePath, nil
}
