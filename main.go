package main

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// ============================================================================
// 1. ВИРТУАЛЬНАЯ ФАЙЛОВАЯ СИСТЕМА (VFS) С КЭШЕМ АРХИВОВ И ПОДДЕРЖКОЙ UAP
// ============================================================================

const (
	maxArchiveEntrySize = 512 << 20 // 512 MiB: защита от повреждённых/злонамеренных записей DAT
	maxArchiveTableSize = 256 << 20 // 256 MiB
)

type resourceSource struct {
	filePath   string
	inArchive  bool
	offset     int64
	size       uint32
	packedSize uint32
	compressed bool
}

type VFS struct {
	files    map[string]resourceSource
	gameDir  string
	mu       sync.RWMutex
	archives map[string]*os.File // кэш открытых дескрипторов DAT-архивов
}

func (v *VFS) Close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, f := range v.archives {
		_ = f.Close()
	}
	v.archives = make(map[string]*os.File)
}

func (v *VFS) getArchiveFile(archivePath string) (*os.File, error) {
	v.mu.RLock()
	f, ok := v.archives[archivePath]
	v.mu.RUnlock()
	if ok {
		return f, nil
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	if f, ok := v.archives[archivePath]; ok {
		return f, nil
	}
	opened, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	v.archives[archivePath] = opened
	return opened, nil
}

func (v *VFS) SourceInfo(virtualPath string) string {
	src, ok := v.files[normalizePath(virtualPath)]
	if !ok {
		return "<не найден в VFS>"
	}
	if v.gameDir != "" {
		if rel, err := filepath.Rel(v.gameDir, src.filePath); err == nil && !strings.HasPrefix(rel, "..") {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(src.filePath)
}

func (v *VFS) Contains(virtualPath string) bool {
	_, ok := v.files[normalizePath(virtualPath)]
	return ok
}

func normalizePath(p string) string {
	return strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
}

// normalizePatchGUID приводит GUID из rules/map.patch к каноническому виду.
// Сохраняет исходное значение для коротких или неизвестных префиксов.
func normalizePatchGUID(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) > 2 && (raw[0] == 'G' || raw[0] == 'g') {
		return "G_" + strings.ReplaceAll(raw[2:], "_", "-")
	}
	return raw
}

func checkMarker(path, expected string) bool {
	if path == "" {
		return false
	}
	data, err := os.ReadFile(path)
	return err == nil && string(data) == expected
}

func findChildCI(dir, target string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	targetLower := strings.ToLower(target)
	for _, e := range entries {
		if strings.ToLower(e.Name()) == targetLower {
			return filepath.Join(dir, e.Name())
		}
	}
	return ""
}

func findChildPathCI(base string, parts ...string) string {
	curr := base
	for _, p := range parts {
		if curr == "" {
			return ""
		}
		curr = findChildCI(curr, p)
	}
	return curr
}

func NewVFS(gameDir, module string) (*VFS, error) {
	vfs := &VFS{
		files:    make(map[string]resourceSource),
		gameDir:  gameDir,
		archives: make(map[string]*os.File),
	}

	// 1. tig.dat
	if p := findChildCI(gameDir, "tig.dat"); p != "" {
		_ = vfs.addArchive(p)
	}

	// 2. Корневые распакованные папки (ниже приоритетом, чем DAT-архивы)
	rootDirs := []string{"art", "proto", "mes", "rules", "scr", "dlg", "maps", "townmap", "worldmap"}
	for _, dir := range rootDirs {
		if p := findChildCI(gameDir, dir); p != "" {
			_ = vfs.addDirectory(p, gameDir)
		}
	}

	// 3. Базовые архивы arcanum*.dat в алфавитном порядке
	entries, err := os.ReadDir(gameDir)
	if err != nil {
		return nil, err
	}
	var baseDats []string
	for _, e := range entries {
		if !e.IsDir() {
			lower := strings.ToLower(e.Name())
			if strings.HasPrefix(lower, "arcanum") && strings.HasSuffix(lower, ".dat") {
				baseDats = append(baseDats, filepath.Join(gameDir, e.Name()))
			}
		}
	}
	sort.Slice(baseDats, func(i, j int) bool {
		return strings.ToLower(filepath.Base(baseDats[i])) < strings.ToLower(filepath.Base(baseDats[j]))
	})
	for _, dat := range baseDats {
		_ = vfs.addArchive(dat)
	}

	// 4. Папка data/
	if p := findChildCI(gameDir, "data"); p != "" {
		_ = vfs.addDirectory(p, p)
	}

	// 5. Поддержка UAP и UAP Hotfix (Arcanum Renaissance)
	var activeUAP, hotfixDir string
	var isFrench, hotfixFrench bool
	manualUAP := findChildCI(gameDir, "Arcanum5.dat") != ""

	if !manualUAP {
		for _, lang := range []string{"fr", "en"} {
			candidate := findChildPathCI(gameDir, "modern-ui", "uap-"+lang, "active")
			if candidate != "" && checkMarker(findChildCI(candidate, "ready"), "2.0.2-"+lang+"-1\n") {
				activeUAP = candidate
				isFrench = (lang == "fr")
				break
			}
		}
	}

	if activeUAP != "" {
		if globalDir := findChildCI(activeUAP, "global"); globalDir != "" {
			uapGlobals := []string{
				"arcanum5.dat", "arcanumxambient.dat", "arcanumxanims1base.dat",
				"arcanumxanims2dupes.dat", "arcanumxanims3uap.dat", "arcanumxraces.dat",
			}
			for _, name := range uapGlobals {
				if p := findChildCI(globalDir, name); p != "" {
					_ = vfs.addArchive(p)
				}
			}
		}
		if isFrench {
			if p := findChildCI(activeUAP, "french-global.dat"); p != "" {
				_ = vfs.addArchive(p)
			}
		}
		if dataDir := findChildCI(activeUAP, "data"); dataDir != "" {
			_ = vfs.addDirectory(dataDir, dataDir)
		}
	}

	// При ручной установке UAP (manualUAP == true) и наличии обеих папок
	// хотфикса приоритет отдаётся английской версии, поэтому перебираем
	// языки в порядке en, fr. При автоматическом UAP условие ниже
	// (activeUAP == "" || isFrench != fr) всё равно оставляет только
	// язык активного UAP, так что порядок не влияет на этот сценарий.
	for _, lang := range []string{"en", "fr"} {
		fr := (lang == "fr")
		if !manualUAP && (activeUAP == "" || isFrench != fr) {
			continue
		}
		var candidate string
		if manualUAP {
			candidate = findChildPathCI(gameDir, "modern-ui", "uap-hotfix", lang, "active")
		} else {
			candidate = findChildCI(activeUAP, "hotfix")
		}
		if candidate == "" {
			continue
		}
		arc8 := findChildCI(candidate, "Arcanum8.dat")
		patch8 := findChildCI(candidate, "Arcanum.PATCH8")
		frMod := findChildCI(candidate, "french-module.dat")

		if checkMarker(findChildCI(candidate, "ready"), "1.1.0-"+lang+"-1\n") &&
			arc8 != "" && patch8 != "" && (!fr || frMod != "") {
			hotfixDir = candidate
			hotfixFrench = fr
			break
		}
	}

	if hotfixDir != "" {
		if arc8 := findChildCI(hotfixDir, "Arcanum8.dat"); arc8 != "" {
			_ = vfs.addArchive(arc8)
		}
	}

	// 6. Модуль, числовые патчи, модульные патчи UAP и распакованная папка модуля
	modulesDir := findChildCI(gameDir, "modules")
	if modulesDir != "" && module != "" {
		if modDat := findChildCI(modulesDir, module+".dat"); modDat != "" {
			_ = vfs.addArchive(modDat)
		}

		modEntries, _ := os.ReadDir(modulesDir)
		type patchFile struct {
			num  int
			path string
		}
		var patches []patchFile
		modLower := strings.ToLower(module)
		prefix := modLower + ".patch"
		for _, e := range modEntries {
			if e.IsDir() {
				continue
			}
			lower := strings.ToLower(e.Name())
			if strings.HasPrefix(lower, prefix) {
				numStr := lower[len(prefix):]
				if n, err := strconv.Atoi(numStr); err == nil {
					patches = append(patches, patchFile{n, filepath.Join(modulesDir, e.Name())})
				}
			}
		}
		sort.Slice(patches, func(i, j int) bool { return patches[i].num < patches[j].num })
		for _, p := range patches {
			_ = vfs.addArchive(p.path)
		}

		if activeUAP != "" {
			if uapModDir := findChildCI(activeUAP, "modules"); uapModDir != "" {
				if modLower == "arcanum" {
					if p1 := findChildCI(uapModDir, "arcanum.patch1"); p1 != "" {
						_ = vfs.addArchive(p1)
					}
					if p9 := findChildCI(uapModDir, "arcanum.patch9"); p9 != "" {
						_ = vfs.addArchive(p9)
					}
					if isFrench {
						if frMod := findChildCI(activeUAP, "french-module.dat"); frMod != "" {
							_ = vfs.addArchive(frMod)
						}
					}
				} else if modLower == "vormantown" {
					if p9 := findChildCI(uapModDir, "vormantown.patch9"); p9 != "" {
						_ = vfs.addArchive(p9)
					}
				}
			}
		}

		if hotfixDir != "" && modLower == "arcanum" {
			if p8 := findChildCI(hotfixDir, "Arcanum.PATCH8"); p8 != "" {
				_ = vfs.addArchive(p8)
			}
			if hotfixFrench {
				if frMod := findChildCI(hotfixDir, "french-module.dat"); frMod != "" {
					_ = vfs.addArchive(frMod)
				}
			}
		}

		if modDir := findChildCI(modulesDir, module); modDir != "" {
			_ = vfs.addDirectory(modDir, modDir)
		}
	}

	if len(vfs.files) == 0 {
		vfs.Close()
		return nil, fmt.Errorf("ресурсы Arcanum не найдены в директории: %s", gameDir)
	}
	return vfs, nil
}

func (v *VFS) addDirectory(dirPath, rootBase string) error {
	return filepath.WalkDir(dirPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(rootBase, path)
		if err != nil {
			return nil
		}
		norm := normalizePath(rel)
		firstSeg := strings.SplitN(norm, "/", 2)[0]
		if firstSeg == "save" || firstSeg == "tigcache" || firstSeg == "screenshots" || strings.HasPrefix(firstSeg, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		v.files[norm] = resourceSource{
			filePath:  path,
			inArchive: false,
			size:      uint32(info.Size()),
		}
		return nil
	})
}

func (v *VFS) addArchive(archivePath string) error {
	f, err := v.getArchiveFile(archivePath)
	if err != nil {
		return err
	}

	stat, err := f.Stat()
	if err != nil {
		return err
	}
	if stat.Size() < 12 {
		return fmt.Errorf("архив %s слишком мал: %d байт", archivePath, stat.Size())
	}
	fileSize := stat.Size()

	footer := make([]byte, 12)
	if _, err := f.ReadAt(footer, fileSize-12); err != nil {
		return err
	}
	sig := binary.LittleEndian.Uint32(footer[0:4])
	tableDist := int64(binary.LittleEndian.Uint32(footer[8:12]))

	footerSize := int64(12)
	if sig == 0x44415431 {
		footerSize = 28
	} else if sig != 0x44415420 {
		return fmt.Errorf("неизвестная сигнатура DAT в %s", archivePath)
	}

	tableOffset := fileSize - 4 - tableDist
	tableLen := tableDist + 4 - footerSize
	if tableOffset < 0 || tableLen < 8 || tableLen > maxArchiveTableSize || tableOffset > fileSize || tableLen > fileSize-tableOffset {
		return fmt.Errorf("некорректные границы таблицы DAT в %s (offset=%d, size=%d)", archivePath, tableOffset, tableLen)
	}

	tableBuf := make([]byte, int(tableLen))
	if _, err := f.ReadAt(tableBuf, tableOffset); err != nil {
		return err
	}

	br := newBinReader(tableBuf)
	tableSize, err := br.u32()
	if err != nil {
		return err
	}
	count, err := br.u32()
	if err != nil {
		return err
	}

	baseOffset := fileSize - tableDist - int64(tableSize)
	if baseOffset < 0 || baseOffset > tableOffset {
		return fmt.Errorf("некорректный baseOffset в %s", archivePath)
	}

	for i := uint32(0); i < count; i++ {
		nameLen, err := br.u32()
		if err != nil || nameLen == 0 || nameLen > 4096 {
			return fmt.Errorf("повреждённая запись %d в таблице DAT %s: некорректная длина имени (%d): %v", i, archivePath, nameLen, err)
		}
		nameBuf, err := br.bytes(int(nameLen))
		if err != nil {
			return fmt.Errorf("повреждённое имя записи %d в DAT %s: %w", i, archivePath, err)
		}
		if nul := bytes.IndexByte(nameBuf, 0); nul >= 0 {
			nameBuf = nameBuf[:nul]
		}
		name := normalizePath(string(nameBuf))
		// Проверяем ошибки чтения всех полей записи архива.
		// При любой ошибке чтения прерываем цикл, чтобы битая запись
		// с нулевыми полями не попала в v.files.
		if _, err := br.u32(); err != nil { // ptr
			return fmt.Errorf("повреждённая запись %q в DAT %s: ptr: %w", name, archivePath, err)
		}
		flags, err := br.u32()
		if err != nil {
			return fmt.Errorf("повреждённая запись %q в DAT %s: flags: %w", name, archivePath, err)
		}
		size, err := br.u32()
		if err != nil {
			return fmt.Errorf("повреждённая запись %q в DAT %s: size: %w", name, archivePath, err)
		}
		packedSize, err := br.u32()
		if err != nil {
			return fmt.Errorf("повреждённая запись %q в DAT %s: packedSize: %w", name, archivePath, err)
		}
		offset, err := br.u32()
		if err != nil {
			return fmt.Errorf("повреждённая запись %q в DAT %s: offset: %w", name, archivePath, err)
		}
		if flags&(0x400|0x800) != 0 {
			continue
		}
		entryOffset := baseOffset + int64(offset)
		entrySize := int64(packedSize)
		if flags&2 == 0 {
			entrySize = int64(size)
		}
		if name == "" || size > maxArchiveEntrySize || packedSize > maxArchiveEntrySize || entryOffset < 0 || entryOffset > tableOffset || entrySize < 0 || entrySize > tableOffset-entryOffset {
			continue
		}
		v.files[name] = resourceSource{
			filePath:   archivePath,
			inArchive:  true,
			offset:     baseOffset + int64(offset),
			size:       size,
			packedSize: packedSize,
			compressed: (flags & 2) != 0,
		}
	}
	return nil
}

func (v *VFS) Read(name string) ([]byte, error) {
	src, ok := v.files[normalizePath(name)]
	if !ok {
		return nil, os.ErrNotExist
	}
	if !src.inArchive {
		return os.ReadFile(src.filePath)
	}
	f, err := v.getArchiveFile(src.filePath)
	if err != nil {
		return nil, err
	}
	if src.size > maxArchiveEntrySize || src.packedSize > maxArchiveEntrySize {
		return nil, fmt.Errorf("запись %s превышает лимит размера (%d/%d байт)", name, src.size, src.packedSize)
	}
	readLen := src.size
	if src.compressed {
		// Защита от повреждённых сжатых записей: если packedSize или size
		// равны нулю, не передаём пустой срез в zlib.NewReader, а
		// возвращаем информативную ошибку.
		if src.packedSize == 0 || src.size == 0 {
			return nil, fmt.Errorf("повреждённая сжатая запись %s в архиве %s (packedSize=%d, size=%d)",
				name, src.filePath, src.packedSize, src.size)
		}
		readLen = src.packedSize
	}
	raw := make([]byte, readLen)
	if _, err := f.ReadAt(raw, src.offset); err != nil {
		return nil, err
	}
	if !src.compressed {
		return raw, nil
	}
	zr, err := zlib.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	// Читаем не более ожидаемого размера + 1, чтобы обнаружить распаковку
	// сверх заявленного размера и не допустить zip-bomb.
	decoded, err := io.ReadAll(io.LimitReader(zr, int64(src.size)+1))
	if err != nil {
		return nil, fmt.Errorf("ошибка распаковки %s из %s: %w", name, src.filePath, err)
	}
	if uint64(len(decoded)) > uint64(src.size) {
		return nil, fmt.Errorf("размер распакованной записи %s превышает заявленный: ожидалось %d, получено более %d байт", name, src.size, src.size)
	}
	if uint64(len(decoded)) < uint64(src.size) {
		return nil, fmt.Errorf("неполные/повреждённые данные %s: ожидалось %d байт, получено %d", name, src.size, len(decoded))
	}
	return decoded, nil
}

// ============================================================================
// 2. БЫСТРЫЙ БИНАРНЫЙ РИДЕР (БЕЗ РЕФЛЕКСИИ) И ДЕКОДИРОВАНИЕ CP1252 / MES
// ============================================================================

type binReader struct {
	data []byte
	pos  int
	end  int
}

func newBinReader(data []byte) *binReader {
	return &binReader{data: data, pos: 0, end: len(data)}
}

func newBinReaderRange(data []byte, start, end int) (*binReader, error) {
	if end == 0 {
		end = len(data)
	}
	if start < 0 || start > end || end > len(data) {
		return nil, fmt.Errorf("некорректные границы бинарного потока [%d:%d]", start, end)
	}
	return &binReader{data: data, pos: start, end: end}, nil
}

func (r *binReader) left() int {
	return r.end - r.pos
}

func (r *binReader) skip(n int) error {
	if n < 0 || n > r.left() {
		return fmt.Errorf("выход за границы потока на позиции %d (пропуск %d)", r.pos, n)
	}
	r.pos += n
	return nil
}

func (r *binReader) u8() (uint8, error) {
	if r.left() < 1 {
		return 0, fmt.Errorf("неожиданный конец потока на позиции %d", r.pos)
	}
	v := r.data[r.pos]
	r.pos++
	return v, nil
}

func (r *binReader) u16() (uint16, error) {
	if r.left() < 2 {
		return 0, fmt.Errorf("неожиданный конец потока на позиции %d", r.pos)
	}
	v := binary.LittleEndian.Uint16(r.data[r.pos : r.pos+2])
	r.pos += 2
	return v, nil
}

func (r *binReader) u32() (uint32, error) {
	if r.left() < 4 {
		return 0, fmt.Errorf("неожиданный конец потока на позиции %d", r.pos)
	}
	v := binary.LittleEndian.Uint32(r.data[r.pos : r.pos+4])
	r.pos += 4
	return v, nil
}

func (r *binReader) u64() (uint64, error) {
	if r.left() < 8 {
		return 0, fmt.Errorf("неожиданный конец потока на позиции %d", r.pos)
	}
	v := binary.LittleEndian.Uint64(r.data[r.pos : r.pos+8])
	r.pos += 8
	return v, nil
}

func (r *binReader) bytes(n int) ([]byte, error) {
	if n < 0 || n > r.left() {
		return nil, fmt.Errorf("выход за границы потока на позиции %d (чтение %d байт)", r.pos, n)
	}
	b := r.data[r.pos : r.pos+n]
	r.pos += n
	return b, nil
}

var cp1252Special = [32]rune{
	0x20AC, 0xFFFD, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021,
	0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0xFFFD, 0x017D, 0xFFFD,
	0xFFFD, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014,
	0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0xFFFD, 0x017E, 0x0178,
}

func cp1252ToUTF8(b []byte) string {
	var sb strings.Builder
	sb.Grow(len(b))
	for _, c := range b {
		if c >= 0x80 && c < 0xA0 {
			sb.WriteRune(cp1252Special[c-0x80])
		} else {
			sb.WriteRune(rune(c))
		}
	}
	return sb.String()
}

func parseMessages(data []byte) map[uint32]string {
	text := cp1252ToUTF8(data)
	res := make(map[uint32]string)
	pos := 0
	for {
		s1 := strings.IndexByte(text[pos:], '{')
		if s1 < 0 {
			break
		}
		s1 += pos
		e1 := strings.IndexByte(text[s1+1:], '}')
		if e1 < 0 {
			break
		}
		e1 += s1 + 1
		idStr := strings.TrimSpace(text[s1+1 : e1])
		pos = e1 + 1
		s2 := strings.IndexByte(text[pos:], '{')
		if s2 < 0 {
			break
		}
		s2 += pos
		e2 := strings.IndexByte(text[s2+1:], '}')
		if e2 < 0 {
			break
		}
		e2 += s2 + 1
		val := text[s2+1 : e2]
		pos = e2 + 1
		if id, err := strconv.ParseUint(idStr, 10, 32); err == nil {
			res[uint32(id)] = strings.TrimSpace(val)
		}
	}
	return res
}

// ============================================================================
// 3. ПАРСЕР ОБЪЕКТОВ И СЕКТОРОВ ARCANUM (ВЕРСИЯ 119)
// ============================================================================

const (
	kindInt32 = iota
	kindInt64
	kindHandle
	kindString
	kindArray4
	kindArray8
	kindArray12
	kindArray16
	kindArray24
)

type fieldSpec struct {
	name string
	kind int
}

var fieldGroups = map[string][]fieldSpec{
	"BASE": {
		{"CURRENT_AID", kindInt32}, {"LOCATION", kindInt64}, {"OFFSET_X", kindInt32}, {"OFFSET_Y", kindInt32},
		{"SHADOW", kindInt32}, {"OVERLAY_FORE", kindArray4}, {"OVERLAY_BACK", kindArray4}, {"UNDERLAY", kindArray4},
		{"BLIT_FLAGS", kindInt32}, {"BLIT_COLOR", kindInt32}, {"BLIT_ALPHA", kindInt32}, {"BLIT_SCALE", kindInt32},
		{"LIGHT_FLAGS", kindInt32}, {"LIGHT_AID", kindInt32}, {"LIGHT_COLOR", kindInt32}, {"OVERLAY_LIGHT_FLAGS", kindArray4},
		{"OVERLAY_LIGHT_AID", kindArray4}, {"OVERLAY_LIGHT_COLOR", kindArray4}, {"FLAGS", kindInt32}, {"SPELL_FLAGS", kindInt32},
		{"BLOCKING_MASK", kindInt32}, {"NAME", kindInt32}, {"DESCRIPTION", kindInt32}, {"AID", kindInt32},
		{"DESTROYED_AID", kindInt32}, {"AC", kindInt32}, {"HP_PTS", kindInt32}, {"HP_ADJ", kindInt32},
		{"HP_DAMAGE", kindInt32}, {"MATERIAL", kindInt32}, {"RESISTANCE_IDX", kindArray4}, {"SCRIPTS_IDX", kindArray12},
		{"SOUND_EFFECT", kindInt32}, {"CATEGORY", kindInt32}, {"PAD_IAS_1", kindArray4}, {"PAD_I64AS_1", kindArray8},
	},
	"WALL":       {{"WALL_FLAGS", kindInt32}, {"WALL_PAD_I_1", kindInt32}, {"WALL_PAD_I_2", kindInt32}, {"WALL_PAD_IAS_1", kindArray4}, {"WALL_PAD_I64AS_1", kindArray8}},
	"PORTAL":     {{"PORTAL_FLAGS", kindInt32}, {"PORTAL_LOCK_DIFFICULTY", kindInt32}, {"PORTAL_KEY_ID", kindInt32}, {"PORTAL_NOTIFY_NPC", kindInt32}, {"PORTAL_PAD_I_1", kindInt32}, {"PORTAL_PAD_I_2", kindInt32}, {"PORTAL_PAD_IAS_1", kindArray4}, {"PORTAL_PAD_I64AS_1", kindArray8}},
	"CONTAINER":  {{"CONTAINER_FLAGS", kindInt32}, {"CONTAINER_LOCK_DIFFICULTY", kindInt32}, {"CONTAINER_KEY_ID", kindInt32}, {"CONTAINER_INVENTORY_NUM", kindInt32}, {"CONTAINER_INVENTORY_LIST_IDX", kindArray24}, {"CONTAINER_INVENTORY_SOURCE", kindInt32}, {"CONTAINER_NOTIFY_NPC", kindInt32}, {"CONTAINER_PAD_I_1", kindInt32}, {"CONTAINER_PAD_I_2", kindInt32}, {"CONTAINER_PAD_IAS_1", kindArray4}, {"CONTAINER_PAD_I64AS_1", kindArray8}},
	"SCENERY":    {{"SCENERY_FLAGS", kindInt32}, {"SCENERY_WHOS_IN_ME", kindHandle}, {"SCENERY_RESPAWN_DELAY", kindInt32}, {"SCENERY_PAD_I_2", kindInt32}, {"SCENERY_PAD_IAS_1", kindArray4}, {"SCENERY_PAD_I64AS_1", kindArray8}},
	"PROJECTILE": {{"PROJECTILE_FLAGS_COMBAT", kindInt32}, {"PROJECTILE_FLAGS_COMBAT_DAMAGE", kindInt32}, {"PROJECTILE_HIT_LOC", kindInt32}, {"PROJECTILE_PARENT_WEAPON", kindHandle}, {"PROJECTILE_PAD_I_1", kindInt32}, {"PROJECTILE_PAD_I_2", kindInt32}, {"PROJECTILE_PAD_IAS_1", kindArray4}, {"PROJECTILE_PAD_I64AS_1", kindArray8}},
	"ITEM": {
		{"ITEM_FLAGS", kindInt32}, {"ITEM_PARENT", kindHandle}, {"ITEM_WEIGHT", kindInt32}, {"ITEM_MAGIC_WEIGHT_ADJ", kindInt32},
		{"ITEM_WORTH", kindInt32}, {"ITEM_MANA_STORE", kindInt32}, {"ITEM_INV_AID", kindInt32}, {"ITEM_INV_LOCATION", kindInt32},
		{"ITEM_USE_AID_FRAGMENT", kindInt32}, {"ITEM_MAGIC_TECH_COMPLEXITY", kindInt32}, {"ITEM_DISCIPLINE", kindInt32}, {"ITEM_DESCRIPTION_UNKNOWN", kindInt32},
		{"ITEM_DESCRIPTION_EFFECTS", kindInt32}, {"ITEM_SPELL_1", kindInt32}, {"ITEM_SPELL_2", kindInt32}, {"ITEM_SPELL_3", kindInt32},
		{"ITEM_SPELL_4", kindInt32}, {"ITEM_SPELL_5", kindInt32}, {"ITEM_SPELL_MANA_STORE", kindInt32}, {"ITEM_AI_ACTION", kindInt32},
		{"ITEM_PAD_I_1", kindInt32}, {"ITEM_PAD_IAS_1", kindArray4}, {"ITEM_PAD_I64AS_1", kindArray8},
	},
	"WEAPON": {
		{"WEAPON_FLAGS", kindInt32}, {"WEAPON_PAPER_DOLL_AID", kindInt32}, {"WEAPON_BONUS_TO_HIT", kindInt32}, {"WEAPON_MAGIC_HIT_ADJ", kindInt32},
		{"WEAPON_DAMAGE_LOWER_IDX", kindArray4}, {"WEAPON_DAMAGE_UPPER_IDX", kindArray4}, {"WEAPON_MAGIC_DAMAGE_ADJ_IDX", kindArray4},
		{"WEAPON_SPEED_FACTOR", kindInt32}, {"WEAPON_MAGIC_SPEED_ADJ", kindInt32}, {"WEAPON_RANGE", kindInt32}, {"WEAPON_MAGIC_RANGE_ADJ", kindInt32},
		{"WEAPON_MIN_STRENGTH", kindInt32}, {"WEAPON_MAGIC_MIN_STRENGTH_ADJ", kindInt32}, {"WEAPON_AMMO_TYPE", kindInt32}, {"WEAPON_AMMO_CONSUMPTION", kindInt32},
		{"WEAPON_MISSILE_AID", kindInt32}, {"WEAPON_VISUAL_EFFECT_AID", kindInt32}, {"WEAPON_CRIT_HIT_CHART", kindInt32}, {"WEAPON_MAGIC_CRIT_HIT_CHANCE", kindInt32},
		{"WEAPON_MAGIC_CRIT_HIT_EFFECT", kindInt32}, {"WEAPON_CRIT_MISS_CHART", kindInt32}, {"WEAPON_MAGIC_CRIT_MISS_CHANCE", kindInt32},
		{"WEAPON_MAGIC_CRIT_MISS_EFFECT", kindInt32}, {"WEAPON_PAD_I_1", kindInt32}, {"WEAPON_PAD_I_2", kindInt32}, {"WEAPON_PAD_IAS_1", kindArray4}, {"WEAPON_PAD_I64AS_1", kindArray8},
	},
	"AMMO":     {{"AMMO_FLAGS", kindInt32}, {"AMMO_QUANTITY", kindInt32}, {"AMMO_TYPE", kindInt32}, {"AMMO_PAD_I_1", kindInt32}, {"AMMO_PAD_I_2", kindInt32}, {"AMMO_PAD_IAS_1", kindArray4}, {"AMMO_PAD_I64AS_1", kindArray8}},
	"ARMOR":    {{"ARMOR_FLAGS", kindInt32}, {"ARMOR_PAPER_DOLL_AID", kindInt32}, {"ARMOR_AC_ADJ", kindInt32}, {"ARMOR_MAGIC_AC_ADJ", kindInt32}, {"ARMOR_RESISTANCE_ADJ_IDX", kindArray4}, {"ARMOR_MAGIC_RESISTANCE_ADJ_IDX", kindArray4}, {"ARMOR_SILENT_MOVE_ADJ", kindInt32}, {"ARMOR_MAGIC_SILENT_MOVE_ADJ", kindInt32}, {"ARMOR_UNARMED_BONUS_DAMAGE", kindInt32}, {"ARMOR_PAD_I_2", kindInt32}, {"ARMOR_PAD_IAS_1", kindArray4}, {"ARMOR_PAD_I64AS_1", kindArray8}},
	"GOLD":     {{"GOLD_FLAGS", kindInt32}, {"GOLD_QUANTITY", kindInt32}, {"GOLD_PAD_I_1", kindInt32}, {"GOLD_PAD_I_2", kindInt32}, {"GOLD_PAD_IAS_1", kindArray4}, {"GOLD_PAD_I64AS_1", kindArray8}},
	"FOOD":     {{"FOOD_FLAGS", kindInt32}, {"FOOD_PAD_I_1", kindInt32}, {"FOOD_PAD_I_2", kindInt32}, {"FOOD_PAD_IAS_1", kindArray4}, {"FOOD_PAD_I64AS_1", kindArray8}},
	"SCROLL":   {{"SCROLL_FLAGS", kindInt32}, {"SCROLL_PAD_I_1", kindInt32}, {"SCROLL_PAD_I_2", kindInt32}, {"SCROLL_PAD_IAS_1", kindArray4}, {"SCROLL_PAD_I64AS_1", kindArray8}},
	"KEY":      {{"KEY_KEY_ID", kindInt32}, {"KEY_PAD_I_1", kindInt32}, {"KEY_PAD_I_2", kindInt32}, {"KEY_PAD_IAS_1", kindArray4}, {"KEY_PAD_I64AS_1", kindArray8}},
	"KEY_RING": {{"KEY_RING_FLAGS", kindInt32}, {"KEY_RING_LIST_IDX", kindArray4}, {"KEY_RING_PAD_I_1", kindInt32}, {"KEY_RING_PAD_I_2", kindInt32}, {"KEY_RING_PAD_IAS_1", kindArray4}, {"KEY_RING_PAD_I64AS_1", kindArray8}},
	"WRITTEN":  {{"WRITTEN_FLAGS", kindInt32}, {"WRITTEN_SUBTYPE", kindInt32}, {"WRITTEN_TEXT_START_LINE", kindInt32}, {"WRITTEN_TEXT_END_LINE", kindInt32}, {"WRITTEN_PAD_I_1", kindInt32}, {"WRITTEN_PAD_I_2", kindInt32}, {"WRITTEN_PAD_IAS_1", kindArray4}, {"WRITTEN_PAD_I64AS_1", kindArray8}},
	"GENERIC":  {{"GENERIC_FLAGS", kindInt32}, {"GENERIC_USAGE_BONUS", kindInt32}, {"GENERIC_USAGE_COUNT_REMAINING", kindInt32}, {"GENERIC_PAD_IAS_1", kindArray4}, {"GENERIC_PAD_I64AS_1", kindArray8}},
	"CRITTER": {
		{"CRITTER_FLAGS", kindInt32}, {"CRITTER_FLAGS2", kindInt32}, {"CRITTER_STAT_BASE_IDX", kindArray4}, {"CRITTER_BASIC_SKILL_IDX", kindArray4},
		{"CRITTER_TECH_SKILL_IDX", kindArray4}, {"CRITTER_SPELL_TECH_IDX", kindArray4}, {"CRITTER_FATIGUE_PTS", kindInt32}, {"CRITTER_FATIGUE_ADJ", kindInt32},
		{"CRITTER_FATIGUE_DAMAGE", kindInt32}, {"CRITTER_CRIT_HIT_CHART", kindInt32}, {"CRITTER_EFFECTS_IDX", kindArray4}, {"CRITTER_EFFECT_CAUSE_IDX", kindArray4},
		{"CRITTER_FLEEING_FROM", kindHandle}, {"CRITTER_PORTRAIT", kindInt32}, {"CRITTER_GOLD", kindHandle}, {"CRITTER_ARROWS", kindHandle},
		{"CRITTER_BULLETS", kindHandle}, {"CRITTER_POWER_CELLS", kindHandle}, {"CRITTER_FUEL", kindHandle}, {"CRITTER_INVENTORY_NUM", kindInt32},
		{"CRITTER_INVENTORY_LIST_IDX", kindArray24}, {"CRITTER_INVENTORY_SOURCE", kindInt32}, {"CRITTER_DESCRIPTION_UNKNOWN", kindInt32}, {"CRITTER_FOLLOWER_IDX", kindArray24},
		{"CRITTER_TELEPORT_DEST", kindInt64}, {"CRITTER_TELEPORT_MAP", kindInt32}, {"CRITTER_DEATH_TIME", kindInt32}, {"CRITTER_AUTO_LEVEL_SCHEME", kindInt32},
		{"CRITTER_PAD_I_1", kindInt32}, {"CRITTER_PAD_I_2", kindInt32}, {"CRITTER_PAD_I_3", kindInt32}, {"CRITTER_PAD_IAS_1", kindArray4}, {"CRITTER_PAD_I64AS_1", kindArray8},
	},
	"PC": {
		{"PC_FLAGS", kindInt32}, {"PC_FLAGS_FATE", kindInt32}, {"PC_REPUTATION_IDX", kindArray4}, {"PC_REPUTATION_TS_IDX", kindArray8},
		{"PC_BACKGROUND", kindInt32}, {"PC_BACKGROUND_TEXT", kindInt32}, {"PC_QUEST_IDX", kindArray16}, {"PC_BLESSING_IDX", kindArray4},
		{"PC_BLESSING_TS_IDX", kindArray8}, {"PC_CURSE_IDX", kindArray4}, {"PC_CURSE_TS_IDX", kindArray8}, {"PC_PARTY_ID", kindInt32},
		{"PC_RUMOR_IDX", kindArray8}, {"PC_PAD_IAS_2", kindArray4}, {"PC_SCHEMATICS_FOUND_IDX", kindArray4}, {"PC_LOGBOOK_EGO_IDX", kindArray4},
		{"PC_FOG_MASK", kindInt32}, {"PC_PLAYER_NAME", kindString}, {"PC_BANK_MONEY", kindInt32}, {"PC_GLOBAL_FLAGS", kindArray4},
		{"PC_GLOBAL_VARIABLES", kindArray4}, {"PC_PAD_I_1", kindInt32}, {"PC_PAD_I_2", kindInt32}, {"PC_PAD_IAS_1", kindArray4}, {"PC_PAD_I64AS_1", kindArray8},
	},
	"NPC": {
		{"NPC_FLAGS", kindInt32}, {"NPC_LEADER", kindHandle}, {"NPC_AI_DATA", kindInt32}, {"NPC_COMBAT_FOCUS", kindHandle},
		{"NPC_WHO_HIT_ME_LAST", kindHandle}, {"NPC_EXPERIENCE_WORTH", kindInt32}, {"NPC_EXPERIENCE_POOL", kindInt32}, {"NPC_WAYPOINTS_IDX", kindArray8},
		{"NPC_WAYPOINT_CURRENT", kindInt32}, {"NPC_STANDPOINT_DAY", kindInt64}, {"NPC_STANDPOINT_NIGHT", kindInt64}, {"NPC_ORIGIN", kindInt32},
		{"NPC_FACTION", kindInt32}, {"NPC_RETAIL_PRICE_MULTIPLIER", kindInt32}, {"NPC_SUBSTITUTE_INVENTORY", kindHandle}, {"NPC_REACTION_BASE", kindInt32},
		{"NPC_SOCIAL_CLASS", kindInt32}, {"NPC_REACTION_PC_IDX", kindArray24}, {"NPC_REACTION_LEVEL_IDX", kindArray4}, {"NPC_REACTION_TIME_IDX", kindArray4},
		{"NPC_WAIT", kindInt32}, {"NPC_GENERATOR_DATA", kindInt32}, {"NPC_PAD_I_1", kindInt32}, {"NPC_DAMAGE_IDX", kindArray4}, {"NPC_SHIT_LIST_IDX", kindArray24},
	},
	"TRAP": {{"TRAP_FLAGS", kindInt32}, {"TRAP_DIFFICULTY", kindInt32}, {"TRAP_PAD_I_2", kindInt32}, {"TRAP_PAD_IAS_1", kindArray4}, {"TRAP_PAD_I64AS_1", kindArray8}},
}

var typeNames = []string{
	"WALL", "PORTAL", "CONTAINER", "SCENERY", "PROJECTILE",
	"WEAPON", "AMMO", "ARMOR", "GOLD", "FOOD", "SCROLL",
	"KEY", "KEY_RING", "WRITTEN", "GENERIC", "PC", "NPC", "TRAP",
}

type gameObject struct {
	ObjectType  uint32
	Prototype   bool
	PrototypeID uint32
	HasGUID     bool   // true только если OID_TYPE_GUID (idBuf == 2)
	GUID        string // заполняется только при HasGUID == true
	LocationX   uint32
	LocationY   uint32
	HasDesc     bool
	Description uint32
	HasName     bool
	NameID      uint32
	// Ключи и замки
	HasKeyID       bool
	KeyID          uint32
	HasLockDiff    bool
	LockDifficulty uint32
	// Флаги объекта (obj_flags / FLAGS)
	HasFlags bool
	Flags    uint32
	// Метаданные расположения на карте
	MapName    string
	SourcePath string // VFS-путь источника (.sec / .mob / бандл)
	// Расширенные поля
	Scripts         map[uint32][]byte // слот -> 12 байт (flags, counters, scriptID)
	HasInvSource    bool
	InventorySource uint32
	InventoryGUIDs  []string // GUID'ы предметов из CRITTER/CONTAINER_INVENTORY_LIST_IDX
	HasInvLoc       bool
	InvLocation     uint32 // ITEM_INV_LOCATION
	Quantity        uint32 // GOLD/AMMO/GENERIC quantity
}

// formatGUID декодирует Windows Mixed-Endian GUID из байтов b[8:24],
// если тип ObjectID == 2 (OID_TYPE_GUID).
func formatGUID(b []byte) (string, bool) {
	if len(b) < 24 || b[0] != 2 || b[1] != 0 {
		return "", false
	}
	d1 := binary.LittleEndian.Uint32(b[8:12])
	d2 := binary.LittleEndian.Uint16(b[12:14])
	d3 := binary.LittleEndian.Uint16(b[14:16])
	return fmt.Sprintf("G_%08X-%04X-%04X-%02X%02X-%02X%02X%02X%02X%02X%02X",
		d1, d2, d3,
		b[16], b[17],
		b[18], b[19], b[20], b[21], b[22], b[23],
	), true
}

func stripLeadingNumericPrefix(name string) string {
	i := 0
	for i < len(name) && name[i] >= '0' && name[i] <= '9' {
		i++
	}
	if i == 0 || i >= len(name) || name[i] != ' ' {
		return name
	}
	rest := strings.TrimSpace(name[i+1:])
	if rest == "" {
		return name
	}
	return rest
}

func readField(r *binReader, spec fieldSpec, obj *gameObject) error {
	if spec.kind == kindInt32 {
		val, err := r.u32()
		if err != nil {
			return err
		}
		switch spec.name {
		case "DESCRIPTION":
			obj.HasDesc = true
			obj.Description = val
		case "NAME":
			obj.HasName = true
			obj.NameID = val
		case "KEY_KEY_ID", "PORTAL_KEY_ID", "CONTAINER_KEY_ID":
			obj.HasKeyID = true
			obj.KeyID = val
		case "CONTAINER_LOCK_DIFFICULTY", "PORTAL_LOCK_DIFFICULTY":
			obj.HasLockDiff = true
			obj.LockDifficulty = val
		case "FLAGS":
			obj.HasFlags = true
			obj.Flags = val
		case "CRITTER_INVENTORY_SOURCE", "CONTAINER_INVENTORY_SOURCE":
			obj.HasInvSource = true
			obj.InventorySource = val
		case "ITEM_INV_LOCATION":
			obj.HasInvLoc = true
			obj.InvLocation = val
		case "GOLD_QUANTITY", "AMMO_QUANTITY", "GENERIC_USAGE_COUNT_REMAINING":
			obj.Quantity = val
		}
		return nil
	}
	present, err := r.u8()
	if err != nil {
		return err
	}
	if present == 0 {
		return nil
	}
	switch spec.kind {
	case kindInt64:
		val, err := r.u64()
		if err != nil {
			return err
		}
		if spec.name == "LOCATION" {
			obj.LocationX = uint32(val)
			obj.LocationY = uint32(val >> 32)
		}
		return nil
	case kindHandle:
		return r.skip(24)
	case kindString:
		length, err := r.u32()
		if err != nil {
			return err
		}
		// В формате Arcanum строки содержат завершающий '\0', не входящий в length
		maxInt := uint64(^uint(0) >> 1)
		if uint64(length) >= maxInt {
			return fmt.Errorf("слишком большая длина строки в поле %s: %d", spec.name, length)
		}
		return r.skip(int(uint64(length) + 1))
	default:
		elemSize, err := r.u32()
		if err != nil {
			return err
		}
		count, err := r.u32()
		if err != nil {
			return err
		}
		if _, err := r.u32(); err != nil { // bitsetID
			return err
		}
		dataLen := int64(elemSize) * int64(count)
		if dataLen < 0 || dataLen > 1<<24 {
			return fmt.Errorf("некорректный размер массива в поле %s", spec.name)
		}
		elemData, err := r.bytes(int(dataLen))
		if err != nil {
			return err
		}
		maskWords, err := r.u32()
		if err != nil {
			return err
		}
		if int64(maskWords)*4 > int64(r.left()) {
			return fmt.Errorf("выход за границы маски массива в поле %s", spec.name)
		}
		var activeIndices []uint32
		if spec.name == "SCRIPTS_IDX" {
			for wIdx := uint32(0); wIdx < maskWords; wIdx++ {
				word, _ := r.u32()
				for bit := uint32(0); bit < 32; bit++ {
					if word&(1<<bit) != 0 {
						activeIndices = append(activeIndices, wIdx*32+bit)
					}
				}
			}
		} else {
			_ = r.skip(int(maskWords) * 4)
		}
		switch spec.name {
		case "SCRIPTS_IDX":
			if obj.Scripts == nil {
				obj.Scripts = make(map[uint32][]byte)
			}
			for i := uint32(0); i < count; i++ {
				if int(i) >= len(activeIndices) {
					break
				}
				slot := activeIndices[i]
				off := int(i) * int(elemSize)
				if off+int(elemSize) > len(elemData) {
					break
				}
				rec := make([]byte, elemSize)
				copy(rec, elemData[off:off+int(elemSize)])
				obj.Scripts[slot] = rec
			}
		case "CRITTER_INVENTORY_LIST_IDX", "CONTAINER_INVENTORY_LIST_IDX":
			for i := uint32(0); i < count; i++ {
				off := int(i) * int(elemSize)
				if off+24 > len(elemData) {
					break
				}
				if guid, ok := formatGUID(elemData[off : off+24]); ok {
					obj.InventoryGUIDs = append(obj.InventoryGUIDs, guid)
				}
			}
		}
		return nil
	}
}

func parseObjects(data []byte, startOffset, endOffset int) ([]gameObject, error) {
	r, err := newBinReaderRange(data, startOffset, endOffset)
	if err != nil {
		return nil, err
	}
	var result []gameObject
	for r.left() > 0 {
		ver, err := r.u32()
		if err != nil || ver != 119 {
			return nil, fmt.Errorf("ошибка версии объекта (ожидается 119, получено %d)", ver)
		}
		protoBuf, err := r.bytes(24)
		if err != nil {
			return nil, err
		}
		idBuf, err := r.bytes(24)
		if err != nil {
			return nil, err
		}
		protoType := binary.LittleEndian.Uint16(protoBuf[0:2])
		isProto := protoType == 0xFFFF
		protoID := binary.LittleEndian.Uint32(protoBuf[8:12])
		if isProto {
			protoID = binary.LittleEndian.Uint32(idBuf[8:12])
		}
		objType, err := r.u32()
		if err != nil {
			return nil, err
		}
		if int(objType) >= len(typeNames) {
			return nil, fmt.Errorf("неизвестный тип объекта: %d", objType)
		}
		var fieldCount uint16
		if !isProto {
			fieldCount, err = r.u16()
			if err != nil {
				return nil, err
			}
			_ = fieldCount
		}
		guid, hasGUID := formatGUID(idBuf)
		obj := gameObject{
			ObjectType:  objType,
			Prototype:   isProto,
			PrototypeID: protoID,
			HasGUID:     hasGUID,
			GUID:        guid,
		}
		groups := []string{"BASE"}
		if objType >= 5 && objType <= 14 {
			groups = append(groups, "ITEM")
		}
		if objType == 15 || objType == 16 {
			groups = append(groups, "CRITTER")
		}
		groups = append(groups, typeNames[objType])
		totalWords := 0
		for _, g := range groups {
			totalWords += (len(fieldGroups[g]) + 31) / 32
		}
		var masks []uint32
		if !isProto {
			masks = make([]uint32, totalWords)
			for i := 0; i < totalWords; i++ {
				m, err := r.u32()
				if err != nil {
					return nil, err
				}
				masks[i] = m
			}
		}
		wordIdx := 0
		for _, g := range groups {
			specs := fieldGroups[g]
			for i, spec := range specs {
				if isProto || (masks[wordIdx+i/32]&(1<<(i%32))) != 0 {
					if err := readField(r, spec, &obj); err != nil {
						return nil, err
					}
				}
			}
			wordIdx += (len(specs) + 31) / 32
		}
		result = append(result, obj)
	}
	return result, nil
}

// sectorScriptAttachment описывает привязку скрипта к тайлу или ко всему сектору.
type sectorScriptAttachment struct {
	IsSectorWide bool     // true для скрипта сектора, false для тайлового скрипта
	TileIndex    uint32   // 0..4095 (для тайловых скриптов)
	LocalX       uint32   // TileIndex % 64
	LocalY       uint32   // TileIndex / 64
	Flags        uint32   // флаги скрипта
	Counters     [4]uint8 // 4 счётчика
	ScriptID     uint32   // ID скрипта
}

// secData содержит полный разобранный контент файла .sec
type secData struct {
	Version      uint32
	TileScripts  []sectorScriptAttachment
	SectorScript *sectorScriptAttachment
	Objects      []gameObject
}

// parseSecFile разбирает заголовок .sec (включая тайловые и секторный скрипты) и статические объекты.
func parseSecFile(data []byte) (secData, error) {
	var res secData
	if len(data) < 20 {
		return res, fmt.Errorf("файл .sec слишком мал")
	}
	r := newBinReader(data)
	lights, err := r.u32()
	if err != nil || lights > uint32(len(data)/48) {
		return res, fmt.Errorf("некорректное количество источников света")
	}
	if err := r.skip(int(lights)*48 + 4096*4); err != nil { // Lights + Tiles
		return res, err
	}
	hasRoofs, err := r.u32()
	if err != nil {
		return res, err
	}
	if hasRoofs == 0 { // В формате .sec 0 означает наличие таблицы крыш (256 * 4 байт)
		if err := r.skip(256 * 4); err != nil {
			return res, err
		}
	}
	version, err := r.u32()
	if err != nil {
		return res, err
	}
	res.Version = version

	// 1. Тайловые скрипты (version >= 0xaa0001): 24 байта на запись
	if version >= 0xaa0001 {
		tileScriptCount, err := r.u32()
		if err != nil {
			return res, err
		}
		if uint64(tileScriptCount) > uint64(r.left()/24) {
			return res, fmt.Errorf("некорректное количество тайловых скриптов: %d", tileScriptCount)
		}
		for i := uint32(0); i < tileScriptCount; i++ {
			if _, err := r.u32(); err != nil { // nodeFlags
				return res, err
			}
			tileIdx, err := r.u32()
			if err != nil {
				return res, err
			}
			flags, err := r.u32()
			if err != nil {
				return res, err
			}
			counters, err := r.u32()
			if err != nil {
				return res, err
			}
			scriptID, err := r.u32()
			if err != nil {
				return res, err
			}
			if _, err := r.u32(); err != nil { // next ptr
				return res, err
			}
			if scriptID != 0 && isValidID(scriptID) {
				res.TileScripts = append(res.TileScripts, sectorScriptAttachment{
					IsSectorWide: false,
					TileIndex:    tileIdx,
					LocalX:       tileIdx % 64,
					LocalY:       tileIdx / 64,
					Flags:        flags,
					Counters: [4]uint8{
						uint8(counters),
						uint8(counters >> 8),
						uint8(counters >> 16),
						uint8(counters >> 24),
					},
					ScriptID: scriptID,
				})
			}
		}
	}

	// 2. Скрипт всего сектора (version >= 0xaa0002): 12 байт
	if version >= 0xaa0002 {
		flags, err := r.u32()
		if err != nil {
			return res, err
		}
		counters, err := r.u32()
		if err != nil {
			return res, err
		}
		scriptID, err := r.u32()
		if err != nil {
			return res, err
		}
		if scriptID != 0 && isValidID(scriptID) {
			res.SectorScript = &sectorScriptAttachment{
				IsSectorWide: true,
				Flags:        flags,
				Counters: [4]uint8{
					uint8(counters),
					uint8(counters >> 8),
					uint8(counters >> 16),
					uint8(counters >> 24),
				},
				ScriptID: scriptID,
			}
		}
	}

	if version >= 0xaa0003 {
		if err := r.skip(24); err != nil { // townmap + settings
			return res, err
		}
	}

	if version >= 0xaa0004 {
		if err := r.skip(512); err != nil { // blocking mask
			return res, err
		}
	}

	if r.pos < 0 || r.pos > len(data)-4 {
		return res, fmt.Errorf("некорректная позиция после заголовка .sec")
	}

	objs, err := parseObjects(data, r.pos, len(data)-4)
	if err != nil {
		return res, err
	}
	expectedObjs := binary.LittleEndian.Uint32(data[len(data)-4:])
	if uint32(len(objs)) != expectedObjs {
		return res, fmt.Errorf("parseSecFile: ожидалось %d объектов, прочитано %d (возможен мусорный хвост)",
			expectedObjs, len(objs))
	}
	res.Objects = objs
	return res, nil
}

// readWorldSector загружает сектор из .sec или разрешает процедурный шаблон из terrain.tdf.
func readWorldSector(vfs *VFS, mapName string, sx, sy uint32) (secData, string, bool, error) {
	base := "maps/" + strings.ToLower(mapName) + "/"
	sectorID := uint64(sx) | (uint64(sy) << 26)
	secPath := fmt.Sprintf("%s%d.sec", base, sectorID)
	if data, err := vfs.Read(secPath); err == nil {
		parsed, err := parseSecFile(data)
		return parsed, secPath, false, err
	}

	// Сектор отсутствует как отдельный .sec — пробуем определить шаблон по terrain.tdf
	prpData, err := vfs.Read(base + "map.prp")
	if err != nil || len(prpData) < 24 {
		return secData{}, "", false, fmt.Errorf("сектор %s не найден и отсутствует map.prp", secPath)
	}
	width := binary.LittleEndian.Uint64(prpData[8:16]) / 64
	height := binary.LittleEndian.Uint64(prpData[16:24]) / 64
	maxInt := uint64(^uint(0) >> 1)
	if width > maxInt/2 {
		return secData{}, "", false, fmt.Errorf("ширина сектора в terrain.tdf слишком велика: %d", width)
	}
	rowBytes := width * 2
	if uint64(sx) >= width || uint64(sy) >= height {
		return secData{}, "", false, fmt.Errorf("координаты сектора (%d, %d) выходят за пределы карты (%d x %d)", sx, sy, width, height)
	}

	tdfData, err := vfs.Read(base + "terrain.tdf")
	if err != nil {
		return secData{}, "", false, fmt.Errorf("сектор %s не найден и отсутствует terrain.tdf", secPath)
	}
	br := newBinReader(tdfData)
	ver, _ := br.u32()
	if ver != 0x3f99999a {
		return secData{}, "", false, fmt.Errorf("неподдерживаемая версия terrain.tdf")
	}
	flags, _ := br.u32()
	_, _ = br.u64() // width
	_, _ = br.u64() // height
	_ = br.skip(8)

	var row []byte
	if (flags & 1) != 0 {
		for r := uint32(0); r <= sy; r++ {
			compSize, err := br.u32()
			if err != nil {
				return secData{}, "", false, err
			}
			if uint64(compSize) > maxInt {
				return secData{}, "", false, fmt.Errorf("размер сжатой строки terrain.tdf слишком велик: %d", compSize)
			}
			compBytes, err := br.bytes(int(compSize))
			if err != nil {
				return secData{}, "", false, err
			}
			if r == sy {
				zr, err := zlib.NewReader(bytes.NewReader(compBytes))
				if err != nil {
					return secData{}, "", false, err
				}
				row, err = io.ReadAll(zr)
				_ = zr.Close()
				if err != nil || uint64(len(row)) < rowBytes {
					return secData{}, "", false, fmt.Errorf("ошибка распаковки строки terrain.tdf")
				}
			}
		}
	} else {
		if rowBytes != 0 && uint64(sy) > ^uint64(0)/rowBytes {
			return secData{}, "", false, fmt.Errorf("смещение строки terrain.tdf переполняет uint64")
		}
		skipBytes := uint64(sy) * rowBytes
		if skipBytes > maxInt {
			return secData{}, "", false, fmt.Errorf("смещение строки terrain.tdf слишком велико: %d", skipBytes)
		}
		if err := br.skip(int(skipBytes)); err != nil {
			return secData{}, "", false, fmt.Errorf("не удалось пропустить данные до строки %d terrain.tdf: %w", sy, err)
		}
		var err error
		row, err = br.bytes(int(rowBytes))
		if err != nil {
			return secData{}, "", false, err
		}
	}

	rowOffset := uint64(sx) * 2
	if rowOffset > uint64(len(row)) || uint64(len(row))-rowOffset < 2 {
		return secData{}, "", false, fmt.Errorf("строка terrain.tdf не содержит тайл (%d, %d)", sx, sy)
	}
	tid := uint32(binary.LittleEndian.Uint16(row[int(rowOffset) : int(rowOffset)+2]))
	if tid == 0xFFFF {
		return secData{}, "", false, fmt.Errorf("ландшафт не определён в точке (%d, %d)", sx, sy)
	}
	from := (tid >> 11) & 31
	to := (tid >> 6) & 31
	shape := (tid >> 2) & 15

	terrainMesData, err := vfs.Read("terrain/terrain.mes")
	if err != nil {
		return secData{}, "", false, fmt.Errorf("не найден terrain/terrain.mes")
	}
	names := make(map[uint32]string)
	for id, text := range parseMessages(terrainMesData) {
		if id < 32 {
			if idx := strings.Index(text, "/b"); idx >= 0 {
				text = text[:idx]
			}
			names[id] = strings.TrimSpace(text)
		}
	}

	var variant int64
	var folder string
	if from == to || shape == 0 {
		v := uint64(tid & 3)
		variant = int64((v % 2) | ((v / 2) << 26))
		folder = names[from]
	} else {
		variants := []int64{-1, 1, (2 << 26) | 1, (1 << 26) | 1, (2 << 26) | 3, 0, (2 << 26) | 2, -1, 3, 2, -1, -1, (2 << 26) | 3, -1, -1, -1}
		variant = variants[shape]
		if variant < 0 {
			from, to = to, from
			variant = variants[15-shape]
		}
		if variant < 0 {
			return secData{}, "", false, fmt.Errorf("неподдерживаемый переход ландшафта (shape=%d)", shape)
		}
		folder = names[from] + " to " + names[to]
	}

	tplPath := fmt.Sprintf("terrain/%s/%d.sec", folder, variant)
	tplBytes, err := vfs.Read(tplPath)
	if err != nil {
		return secData{}, "", false, fmt.Errorf("отсутствует шаблон ландшафта %s", tplPath)
	}
	parsed, err := parseSecFile(tplBytes)
	return parsed, tplPath, true, err
}

func mobileBundleName(mapFolder string) string {
	b := []byte(mapFolder)
	for i, c := range b {
		switch {
		case c >= 'A' && c <= 'Z':
			b[i] = 'A' + (c-'A'+13)%26
		case c >= 'a' && c <= 'z':
			b[i] = 'a' + (c-'a'+13)%26
		}
	}
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	return "maps/" + strings.ToLower(string(b))
}

// ============================================================================
// 4. ПОИСКОВИК НПС И ТОЧКА ВХОДА CLI
// ============================================================================

var mapPatchAttrs = map[string]bool{
	"known_name": true, "internal_name": true, "alignment": true,
	"origin": true, "notify_npc": true, "magic_hit_adjust": true,
	"obj_flag": true, "item_flag": true, "npc_flag": true,
	"training": true, "script": true, "daystand": true, "nightstand": true,
}

func isKnownAttr(token string) bool {
	return mapPatchAttrs[token]
}

var objFlagBits = map[string]uint32{
	"OF_DESTROYED": 1 << 0, "OF_OFF": 1 << 1, "OF_FLAT": 1 << 2, "OF_TEXT": 1 << 3,
	"OF_SEE_THROUGH": 1 << 4, "OF_SHOOT_THROUGH": 1 << 5, "OF_TRANSLUCENT": 1 << 6, "OF_SHROUD": 1 << 7,
	"OF_DONTDRAW": 1 << 8, "OF_INVISIBLE": 1 << 9, "OF_NO_BLOCK": 1 << 10, "OF_CLICK_THROUGH": 1 << 11,
	"OF_INVULNERABLE": 1 << 12, "OF_PERSISTENT": 1 << 13, "OF_SHRUNK": 1 << 14, "OF_NO_TRANSFER": 1 << 15,
	"OF_DISALLOW_WELD": 1 << 16, "OF_IS_FLYING": 1 << 17, "OF_NO_ENTER": 1 << 18, "OF_FROZEN": 1 << 19,
	"OF_TELEPORTED": 1 << 20, "OF_NO_AUTO_ANIMATE": 1 << 21, "OF_DONTLIGHT": 1 << 22, "OF_EXTENT_KNOWN": 1 << 23,
	"OF_NO_PATH": 1 << 24, "OF_WADING": 1 << 25, "OF_STONED": 1 << 27, "OF_DYNAMIC": 1 << 28,
	"OF_HOSTILE": 1 << 29, "OF_WATER_WALKING": 1 << 30, "OF_CAST_SHADOW": 1 << 31,
}

var objFlagNames = []struct {
	bit  uint32
	name string
}{
	{1 << 0, "OF_DESTROYED"}, {1 << 1, "OF_OFF"}, {1 << 2, "OF_FLAT"}, {1 << 3, "OF_TEXT"},
	{1 << 4, "OF_SEE_THROUGH"}, {1 << 5, "OF_SHOOT_THROUGH"}, {1 << 6, "OF_TRANSLUCENT"}, {1 << 7, "OF_SHROUD"},
	{1 << 8, "OF_DONTDRAW"}, {1 << 9, "OF_INVISIBLE"}, {1 << 10, "OF_NO_BLOCK"}, {1 << 11, "OF_CLICK_THROUGH"},
	{1 << 12, "OF_INVULNERABLE"}, {1 << 13, "OF_PERSISTENT"}, {1 << 14, "OF_SHRUNK"}, {1 << 15, "OF_NO_TRANSFER"},
	{1 << 16, "OF_DISALLOW_WELD"}, {1 << 17, "OF_IS_FLYING"}, {1 << 18, "OF_NO_ENTER"}, {1 << 19, "OF_FROZEN"},
	{1 << 20, "OF_TELEPORTED"}, {1 << 21, "OF_NO_AUTO_ANIMATE"}, {1 << 22, "OF_DONTLIGHT"}, {1 << 23, "OF_EXTENT_KNOWN"},
	{1 << 24, "OF_NO_PATH"}, {1 << 25, "OF_WADING"}, {1 << 27, "OF_STONED"}, {1 << 28, "OF_DYNAMIC"},
	{1 << 29, "OF_HOSTILE"}, {1 << 30, "OF_WATER_WALKING"}, {1 << 31, "OF_CAST_SHADOW"},
}

func formatObjFlags(flags uint32) string {
	var names []string
	for _, fn := range objFlagNames {
		if flags&fn.bit != 0 {
			names = append(names, fn.name)
		}
	}
	if len(names) == 0 {
		return fmt.Sprintf("нет (0x%08X)", flags)
	}
	return strings.Join(names, " | ") + fmt.Sprintf(" (0x%08X)", flags)
}

type npcHit struct {
	Name        string
	DynamicName string // не пусто, если найден по динамическому имени из .dlg
	MapName     string
	Source      string
	PrototypeID uint32
	GUID        string
	TileX       uint32
	TileY       uint32
	SectorX     uint32
	SectorY     uint32
}

// runScriptObjectSearch выводит полный список объектов, привязанных к скрипту
// (режим -script <ScriptID>). Является продолжением усечённых списков
// "Привязан к объектам" в выводе -details: там показываются первые 5 объектов,
// здесь — все, включая привязки на уровне прототипов.
func runScriptObjectSearch(vfs *VFS, idx *contentIndex, query string) {
	cleaned := strings.TrimPrefix(strings.TrimSpace(query), "#")
	scriptID, err := strconv.ParseUint(strings.TrimSpace(cleaned), 10, 32)
	if err != nil || !isValidID(uint32(scriptID)) {
		fmt.Fprintf(os.Stderr, "Некорректный ScriptID: %q (ожидалось число, например: -script 1757)\n", query)
		os.Exit(1)
	}
	sid := uint32(scriptID)

	fmt.Printf("\n=== Объекты, привязанные к скрипту #%d ===\n", sid)
	if scrPath, ok := idx.scripts[sid]; ok {
		fmt.Printf("  Файл скрипта: %s\n", scrPath)
	} else {
		fmt.Printf("  Файл скрипта: <.scr #%d не найден>\n", sid)
	}
	if desc, ok := idx.scriptDescs[sid]; ok && desc != "" {
		fmt.Printf("  Описание: \"%s\"\n", desc)
	}

	refs := idx.objectsByScriptID[sid]
	if len(refs) == 0 {
		fmt.Println("  Привязанных объектов не найдено.")
		return
	}

	// Детерминированный порядок: сначала привязки на уровне прототипов,
	// затем экземпляры; внутри группы — по ProtoID и GUID.
	sorted := make([]objectRef, len(refs))
	copy(sorted, refs)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Inherited != sorted[j].Inherited {
			return sorted[i].Inherited
		}
		if sorted[i].ProtoID != sorted[j].ProtoID {
			return sorted[i].ProtoID < sorted[j].ProtoID
		}
		return sorted[i].GUID < sorted[j].GUID
	})

	fmt.Printf("  Всего привязок: %d\n", len(sorted))
	for _, ref := range sorted {
		name := ""
		if ref.HasGUID {
			if obj, ok := idx.objectsByGUID[ref.GUID]; ok && idx.resolveName != nil {
				name = idx.resolveName(*obj)
			}
		} else {
			if proto, ok := idx.protosByID[ref.ProtoID]; ok && idx.resolveName != nil {
				name = idx.resolveName(proto)
			}
		}
		if name == "" {
			name = ref.TypeName
		}
		origin := ""
		if ref.Inherited {
			origin = " [прототип]"
		}
		fmt.Printf("  • %s — %s (Proto #%d, Slot %d", name, ref.TypeName, ref.ProtoID, ref.ScriptSlot)
		if ref.HasGUID {
			fmt.Printf(", GUID: %s", ref.GUID)
		}
		fmt.Printf("%s)\n", origin)
		if ref.VFSPath != "" {
			fmt.Printf("      Путь: %s [источник: %s]\n",
				ref.VFSPath, vfs.SourceInfo(ref.VFSPath))
		}
	}
}

func main() {
	gamePath := flag.String("game", ".", "Путь к корневой папке Arcanum")
	moduleName := flag.String("module", "Arcanum", "Имя модуля (по умолчанию Arcanum)")
	query := flag.String("name", "", "Фильтр по имени НПС (без учёта регистра)")
	guidFilter := flag.String("guid", "", "Фильтр по GUID НПС (подстрока без учёта регистра или точное совпадение)")
	itemQuery := flag.String("item", "", "Поиск предмета по названию или ProtoID")
	keyQuery := flag.String("key", "", "Поиск ключа/замка по названию, описанию из gamekey.mes или KeyID")
	containerQuery := flag.String("container", "", "Поиск контейнеров по имени, ProtoID, GUID, карте или сектору (формат: map_name:X,Y или map_name:SectorID)")
	questQuery := flag.String("quest", "", "Поиск квеста по названию или ID")
	sectorQuery := flag.String("sector", "", "Поиск всех скриптов в секторе (формат: map_name:X,Y или map_name:SectorID)")
	scriptQuery := flag.String("script", "", "Полный список объектов, привязанных к скрипту (по ScriptID)")
	dialogQuery := flag.String("dialog", "", "Поиск диалогов по DialogID, имени .dlg-файла или подстроке в репликах")
	gfQuery := flag.String("gf", "", "Поиск упоминаний глобального флага (gf) или глобальной переменной (gv) по ID (например: -gf 42)")
	detailsFlag := flag.Bool("details", false, "Показывать скрипты, диалоги и инвентарь найденных NPC")

	// Кастомная справка с группировкой параметров.
	flag.Usage = func() {
		out := flag.CommandLine.Output()
		bin := filepath.Base(os.Args[0])

		fmt.Fprintf(out, "Использование:\n  %s [параметры]\n\n", bin)

		printFlag := func(name string) {
			if f := flag.Lookup(name); f != nil {
				fmt.Fprintf(out, "  %-22s %s\n", "-"+name, f.Usage)
			}
		}

		fmt.Fprintln(out, "Основные параметры:")
		printFlag("game")
		printFlag("module")

		fmt.Fprintln(out, "\nПоиск NPC:")
		printFlag("name")
		printFlag("guid")
		printFlag("details")

		fmt.Fprintln(out, "\nСпециализированные режимы поиска:")
		printFlag("item")
		printFlag("key")
		printFlag("container")
		printFlag("quest")
		printFlag("dialog")
		printFlag("sector")
		printFlag("script")
		printFlag("gf")

		fmt.Fprintln(out, "\nСправка:")
		fmt.Fprintf(out, "  %-22s %s\n", "-h, --help", "Показать эту справку")

		fmt.Fprintln(out, "\nПримеры использования:")
		fmt.Fprintf(out, "  %s -name \"Virgil\" -details\n", bin)
		fmt.Fprintf(out, "  %s -item \"Healing Potion\"\n", bin)
		fmt.Fprintf(out, "  %s -container \"arcanum1-024-fixed:1409,1314\"\n", bin)
		fmt.Fprintf(out, "  %s -quest \"The Blades of Xerxes\"\n", bin)
		fmt.Fprintf(out, "  %s -gf 42\n", bin)
		fmt.Fprintf(out, "  %s -sector \"arcanum1-024-fixed:1409,1314\"\n", bin)
	}

	// Без аргументов показываем справку вместо индексации текущей директории.
	if len(os.Args) == 1 {
		flag.Usage()
		os.Exit(0)
	}

	flag.Parse()

	fmt.Printf("Индексация архивов и папок в %s...\n", *gamePath)
	vfs, err := NewVFS(*gamePath, *moduleName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Ошибка инициализации VFS: %v\n", err)
		os.Exit(1)
	}
	defer vfs.Close()

	fmt.Printf("Проиндексировано файлов: %d\n", len(vfs.files))

	// Загрузка словаря имён
	descriptions := make(map[uint32]string)
	for _, mesFile := range []string{
		"mes/description.mes", "mes/gamedesc.mes",
		"mes/item_effect.mes", "mes/gameitemeffect.mes", "mes/oname.mes",
		"oemes/description.mes", "oemes/gamedesc.mes",
		"oemes/item_effect.mes", "oemes/gameitemeffect.mes", "oemes/oname.mes",
	} {
		if data, err := vfs.Read(mesFile); err == nil {
			for id, text := range parseMessages(data) {
				if text != "" {
					descriptions[id] = text
				}
			}
		}
	}

	// Загрузка прототипов из .pro файлов
	protos := make(map[uint32]gameObject)
	for path := range vfs.files {
		if strings.HasPrefix(path, "proto/") && strings.HasSuffix(path, ".pro") {
			if data, err := vfs.Read(path); err == nil {
				if objs, err := parseObjects(data, 0, len(data)); err == nil && len(objs) == 1 {
					if fileProtoID, ok := extractLeadingNumber(filepath.Base(path)); ok {
						objs[0].PrototypeID = fileProtoID
					}
					objs[0].SourcePath = path
					protos[objs[0].PrototypeID] = objs[0]
				}
			}
		}
	}

	// Резервные имена из текстовых таблиц rules/npc.txt, monster.txt, unique.txt
	ruleProtoNames := make(map[uint32]string)
	for _, ruleFile := range []string{"rules/npc.txt", "rules/monster.txt", "rules/unique.txt"} {
		if data, err := vfs.Read(ruleFile); err == nil {
			for _, line := range strings.Split(cp1252ToUTF8(data), "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "//") {
					continue
				}
				cols := strings.Split(line, "\t")
				if len(cols) >= 2 {
					if id, err := strconv.ParseUint(strings.TrimSpace(cols[0]), 10, 32); err == nil {
						ruleProtoNames[uint32(id)] = strings.TrimSpace(cols[1])
					}
				}
			}
		}
	}

	// Фильтрация технических строк характеристик из UAP: в патче UAP в
	// mes/description.mes под некоторыми ID (например #8189) записаны строки
	// статов брони вида "AC:3(+15) DR:7 PE:-1" — они не являются названиями
	// предметов и не должны использоваться как имя.
	descName := func(id uint32) string {
		text := descriptions[id]
		if strings.HasPrefix(text, "AC:") || strings.Contains(text, "DR:") ||
			strings.HasPrefix(text, "D:") {
			return ""
		}
		return text
	}

	resolveName := func(obj gameObject) string {
		var name string
		if obj.HasName {
			name = descName(obj.NameID)
		}
		if name == "" {
			if p, ok := protos[obj.PrototypeID]; ok && p.HasName {
				name = descName(p.NameID)
			}
		}
		if name == "" && obj.HasDesc {
			name = descName(obj.Description)
		}
		if name == "" {
			if p, ok := protos[obj.PrototypeID]; ok && p.HasDesc {
				name = descName(p.Description)
			}
		}
		// ВАЖНО: пространство имён PrototypeID в общем случае НЕ совпадает
		// со словарями gamedesc.mes / description.mes (двери #2028 ошибочно
		// получали имя "Staff of Restoration"), поэтому основной lookup
		// выполняется через NameID / Description самого объекта или его
		// прототипа, затем — через ruleProtoNames.
		//
		// ИСКЛЮЧЕНИЕ (fallback последней надежды): встроенные предметы без
		// .pro-файла (патроны AMMO, расходники GENERIC и т. п.) не существуют
		// в proto/*.pro — движок Arcanum создаёт их в памяти и ставит им
		// OBJ_F_DESCRIPTION = PrototypeID. Для таких объектов имя берём из
		// descriptions[obj.PrototypeID]. Поиск выполняется ТОЛЬКО если
		// .pro-файл для этого PrototypeID отсутствует и у объекта/прототипа
		// нет собственного NameID/Description: у кастомных предметов с .pro
		// (например, топор #6051) собственный NameID резолвится выше и
		// перекрывает встроенный слот 6051 ("Fine Steel Dagger"), а объекты
		// с .pro-файлом (двери и т. д.) не получают ложных имён.
		if name == "" {
			name = ruleProtoNames[obj.PrototypeID]
		}
		if name == "" && obj.PrototypeID > 0 {
			if _, hasPro := protos[obj.PrototypeID]; !hasPro {
				name = descName(obj.PrototypeID)
			}
		}
		if name == "" {
			typeName := "UNKNOWN"
			if int(obj.ObjectType) < len(typeNames) {
				typeName = typeNames[obj.ObjectType]
			}
			// Корректные дефолтные имена для золота и патронов без .pro-имени:
			// у кастомных прототипов из UAP (GOLD #9076, AMMO #7059) текстовое
			// имя в .pro не задано, и без этой подстановки выводится техническая
			// заглушка "GOLD #9076" / "AMMO #7059".
			switch obj.ObjectType {
			case 8: // GOLD
				name = "Gold"
			case 6: // AMMO
				name = "Ammo"
			default:
				name = fmt.Sprintf("%s #%d", typeName, obj.PrototypeID)
			}
		}
		return stripLeadingNumericPrefix(name)
	}

	// Сбор всех карт из VFS
	mapNamesSet := make(map[string]bool)
	for path := range vfs.files {
		if strings.HasPrefix(path, "maps/") {
			parts := strings.Split(path, "/")
			if len(parts) >= 3 && parts[1] != "" {
				mapNamesSet[parts[1]] = true
			}
		}
	}
	var mapNames []string
	for m := range mapNamesSet {
		mapNames = append(mapNames, m)
	}
	sort.Strings(mapNames)

	var allObjects []*gameObject
	objectsByGUID := make(map[string]*gameObject)

	// Сканирование каждой карты (сначала бандл, затем одиночные .mob без дублей и .sec)
	for _, mapName := range mapNames {
		prefix := "maps/" + mapName + "/"
		mapMobiles := make(map[string]*gameObject)

		// 1. Общий мобильный бандл карты
		bundlePath := mobileBundleName(mapName)
		if data, err := vfs.Read(bundlePath); err == nil && len(data) >= 16 {
			if objs, err := parseObjects(data, 16, len(data)); err == nil {
				for i := range objs {
					obj := &objs[i]
					obj.MapName = mapName
					obj.SourcePath = bundlePath
					if obj.HasGUID {
						mapMobiles[obj.GUID] = obj
					} else {
						allObjects = append(allObjects, obj)
					}
				}
			}
		}

		// 2. Сектора (.sec) и одиночные мобильные файлы (g_*.mob)
		var secPaths, mobPaths []string
		for path := range vfs.files {
			if !strings.HasPrefix(path, prefix) {
				continue
			}
			if strings.HasSuffix(path, ".sec") {
				secPaths = append(secPaths, path)
			} else if strings.HasSuffix(path, ".mob") {
				mobPaths = append(mobPaths, path)
			}
		}
		sort.Strings(secPaths)
		sort.Strings(mobPaths)

		for _, path := range mobPaths {
			if data, err := vfs.Read(path); err == nil {
				if objs, err := parseObjects(data, 0, len(data)); err == nil {
					for i := range objs {
						obj := &objs[i]
						obj.MapName = mapName
						obj.SourcePath = path
						if obj.HasGUID {
							mapMobiles[obj.GUID] = obj // одиночный .mob перезаписывает версию из бандла
						} else {
							allObjects = append(allObjects, obj)
						}
					}
				}
			}
		}

		mobileGUIDs := make([]string, 0, len(mapMobiles))
		for guid := range mapMobiles {
			mobileGUIDs = append(mobileGUIDs, guid)
		}
		sort.Strings(mobileGUIDs)
		for _, guid := range mobileGUIDs {
			ptr := mapMobiles[guid]
			allObjects = append(allObjects, ptr)
			objectsByGUID[ptr.GUID] = ptr
		}

		for _, path := range secPaths {
			if data, err := vfs.Read(path); err == nil {
				if sec, err := parseSecFile(data); err == nil {
					for i := range sec.Objects {
						obj := &sec.Objects[i]
						obj.MapName = mapName
						obj.SourcePath = path
						// Приоритет источников для объектов с GUID:
						// одиночный .mob > мобильный бандл карты > статический .sec.
						// К моменту разбора .sec все GUID из .mob и бандла уже
						// перенесены из mapMobiles в objectsByGUID, поэтому если
						// GUID уже присутствует в objectsByGUID — это версия с
						// более высоким приоритетом, и статическую версию из .sec
						// пропускаем, не дописывая её в allObjects и не затирая
						// objectsByGUID. Так каждый уникальный GUID попадает в
						// allObjects ровно один раз, и allObjects согласован с
						// objectsByGUID. Объекты без GUID добавляются напрямую.
						if obj.HasGUID {
							if _, exists := objectsByGUID[obj.GUID]; exists {
								continue
							}
							objectsByGUID[obj.GUID] = obj
						}
						allObjects = append(allObjects, obj)
					}
				}
			}
		}
	}

	// === Применение рантайм-патчей из rules/map.patch ДО фильтрации NPC ===
	if patchData, err := vfs.Read("rules/map.patch"); err == nil {
		patchText := cp1252ToUTF8(patchData)
		for _, line := range strings.Split(patchText, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			colonIdx := strings.Index(line, ":")
			if colonIdx < 0 {
				continue
			}
			rawGUID := strings.TrimSpace(line[:colonIdx])
			attrs := strings.TrimSpace(line[colonIdx+1:])
			normalizedGUID := normalizePatchGUID(rawGUID)
			obj, found := objectsByGUID[normalizedGUID]
			if !found {
				continue
			}
			tokens := strings.Fields(attrs)
			i := 0
			for i < len(tokens) {
				attr := tokens[i]
				switch attr {
				case "known_name", "internal_name":
					if i+1 < len(tokens) {
						if id, err := strconv.ParseUint(tokens[i+1], 10, 32); err == nil {
							obj.HasName = true
							obj.NameID = uint32(id)
						}
						i += 2
					} else {
						i++
					}
				case "script":
					if i+2 < len(tokens) {
						if slot, err := strconv.ParseUint(tokens[i+1], 10, 32); err == nil {
							if scriptID, err := strconv.ParseUint(tokens[i+2], 10, 32); err == nil {
								if obj.Scripts == nil {
									obj.Scripts = make(map[uint32][]byte)
								}
								rec := make([]byte, 12)
								if existing, ok := obj.Scripts[uint32(slot)]; ok && len(existing) >= 12 {
									copy(rec, existing)
								}
								binary.LittleEndian.PutUint32(rec[8:12], uint32(scriptID))
								obj.Scripts[uint32(slot)] = rec
							}
						}
						i += 3
					} else {
						i++
					}
				case "obj_flag":
					if i+1 < len(tokens) {
						flagToken := tokens[i+1]
						removeFlag := strings.HasPrefix(flagToken, "!")
						if removeFlag {
							flagToken = flagToken[1:]
						}
						if bit, ok := objFlagBits[flagToken]; ok {
							obj.HasFlags = true
							if removeFlag {
								obj.Flags &^= bit
							} else {
								obj.Flags |= bit
							}
						}
						i += 2
					} else {
						i++
					}
				default:
					i++
					for i < len(tokens) && !isKnownAttr(tokens[i]) {
						i++
					}
				}
			}
		}
	}

	// Построение индекса владельцев предметов после применения патчей
	ownerByItemGUID := make(map[string]*gameObject)
	for _, obj := range allObjects {
		for _, itemGUID := range obj.InventoryGUIDs {
			if itemGUID != "" {
				if _, exists := ownerByItemGUID[itemGUID]; !exists {
					ownerByItemGUID[itemGUID] = obj
				}
			}
		}
	}

	// === Режим поиска всех скриптов в секторе (-sector) ===
	if *sectorQuery != "" {
		idx := buildContentIndex(vfs, protos, allObjects, objectsByGUID, ownerByItemGUID, resolveName, descName)
		runSectorScriptSearch(vfs, idx, *sectorQuery)
		return
	}

	// === Режим поиска предметов ===
	if *itemQuery != "" {
		idx := buildContentIndex(vfs, protos, allObjects, objectsByGUID, ownerByItemGUID, resolveName, descName)
		runItemSearch(vfs, idx, *itemQuery)
		return
	}

	// === Режим поиска ключей и замков ===
	if *keyQuery != "" {
		idx := buildContentIndex(vfs, protos, allObjects, objectsByGUID, ownerByItemGUID, resolveName, descName)
		runKeySearch(vfs, idx, *keyQuery)
		return
	}

	// === Режим поиска контейнеров и тайников ===
	if *containerQuery != "" {
		idx := buildContentIndex(vfs, protos, allObjects, objectsByGUID, ownerByItemGUID, resolveName, descName)
		runContainerSearch(vfs, idx, *containerQuery)
		return
	}

	// === Режим поиска квестов ===
	if *questQuery != "" {
		idx := buildContentIndex(vfs, protos, allObjects, objectsByGUID, ownerByItemGUID, resolveName, descName)
		runQuestSearch(vfs, idx, *questQuery)
		return
	}

	// === Режим вывода всех объектов, привязанных к скрипту (-script) ===
	if *scriptQuery != "" {
		idx := buildContentIndex(vfs, protos, allObjects, objectsByGUID, ownerByItemGUID, resolveName, descName)
		runScriptObjectSearch(vfs, idx, *scriptQuery)
		return
	}

	// === Режим поиска диалогов (-dialog) ===
	if *dialogQuery != "" {
		idx := buildContentIndex(vfs, protos, allObjects, objectsByGUID, ownerByItemGUID, resolveName, descName)
		runDialogSearch(vfs, idx, *dialogQuery)
		return
	}

	// === Режим поиска глобальных флагов и переменных (-gf) ===
	if *gfQuery != "" {
		idx := buildContentIndex(vfs, protos, allObjects, objectsByGUID, ownerByItemGUID, resolveName, descName)
		runGlobalFlagSearch(vfs, idx, *gfQuery)
		return
	}

	// Фильтрация NPC (выполняется ПОСЛЕ применения rules/map.patch)
	// Если задан -name, строим contentIndex для доступа к динамическим
	// именам из .dlg (kn/known_name), иначе NPC с общим именем вроде
	// "Unique NPC" не были бы найдены по настоящему имени.
	var idx *contentIndex
	if *query != "" || *detailsFlag {
		idx = buildContentIndex(vfs, protos, allObjects, objectsByGUID, ownerByItemGUID, resolveName, descName)
	}

	var hits []npcHit
	queryLower := strings.ToLower(*query)
	guidLower := strings.ToLower(*guidFilter)
	for _, obj := range allObjects {
		if obj.ObjectType != 16 {
			continue
		}
		name := resolveName(*obj)
		dynamicName := ""
		if queryLower != "" {
			if !strings.Contains(strings.ToLower(name), queryLower) {
				// Проверяем динамические имена из .dlg.
				if idx != nil {
					for _, dn := range idx.dynamicNamesByGUID[obj.GUID] {
						if strings.Contains(strings.ToLower(dn), queryLower) {
							dynamicName = dn
							break
						}
					}
				}
				if dynamicName == "" {
					continue
				}
			}
		}
		if guidLower != "" && !strings.Contains(strings.ToLower(obj.GUID), guidLower) {
			continue
		}
		hits = append(hits, npcHit{
			Name:        name,
			DynamicName: dynamicName,
			MapName:     obj.MapName,
			Source:      filepath.Base(obj.SourcePath),
			PrototypeID: obj.PrototypeID,
			GUID:        obj.GUID,
			TileX:       obj.LocationX,
			TileY:       obj.LocationY,
			SectorX:     obj.LocationX / 64,
			SectorY:     obj.LocationY / 64,
		})
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Name != hits[j].Name {
			return hits[i].Name < hits[j].Name
		}
		return hits[i].MapName < hits[j].MapName
	})

	fmt.Printf("\nНайдено совпадений: %d\n", len(hits))
	fmt.Println(strings.Repeat("-", 110))
	for _, h := range hits {
		displayName := h.Name
		if h.DynamicName != "" {
			displayName = fmt.Sprintf("%s (в диалоге: %s)", h.Name, h.DynamicName)
		}
		fmt.Printf("%-26s | Карта: %-20s | Сектор: (%4d, %4d) | Proto: #%-5d | GUID: %s\n",
			displayName, h.MapName, h.SectorX, h.SectorY, h.PrototypeID, h.GUID)
	}

	if *detailsFlag {
		if idx == nil {
			idx = buildContentIndex(vfs, protos, allObjects, objectsByGUID, ownerByItemGUID, resolveName, descName)
		}
		for _, h := range hits {
			npcObj, ok := objectsByGUID[h.GUID]
			headerName := h.Name
			if h.DynamicName != "" {
				headerName = fmt.Sprintf("%s (в диалоге: %s)", h.Name, h.DynamicName)
			}
			fmt.Printf("\n=== %s (%s, Proto #%d, GUID: %s) ===\n", headerName, h.MapName, h.PrototypeID, h.GUID)
			if !ok {
				fmt.Println("  <объект не найден в objectsByGUID>")
				continue
			}
			d := idx.inspectNPC(vfs, *npcObj)
			printNPCDetails(d)
		}
	}
}
