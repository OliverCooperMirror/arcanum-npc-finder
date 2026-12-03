package main

// ============================================================================
// npc_details.go — детальный анализ NPC, граф скриптов, транзитивный поиск,
// полный индекс упоминаний сущностей и анализ скриптов сектора (-sector).
// ============================================================================

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// ---------------------------------------------------------------------------
// 1. КОНСТАНТЫ ОПКОДОВ И ИМЕНА ТОЧЕК ПРИВЯЗКИ
// ---------------------------------------------------------------------------

var attachmentNames = []string{
	"SAP_EXAMINE", "SAP_USE", "SAP_DESTROY", "SAP_UNLOCK", "SAP_GET", "SAP_DROP",
	"SAP_THROW", "SAP_HIT", "SAP_MISS", "SAP_DIALOG", "SAP_FIRST_HEARTBEAT",
	"SAP_CATCHING_THIEF_PC", "SAP_DYING", "SAP_ENTER_COMBAT", "SAP_EXIT_COMBAT",
	"SAP_START_COMBAT", "SAP_END_COMBAT", "SAP_BUY_OBJECT", "SAP_RESURRECT",
	"SAP_HEARTBEAT", "SAP_LEADER_KILLING", "SAP_INSERT_ITEM", "SAP_WILL_KOS",
	"SAP_TAKING_DAMAGE", "SAP_WIELD_ON", "SAP_WIELD_OFF", "SAP_CRITTER_HITS",
	"SAP_NEW_SECTOR", "SAP_REMOVE_ITEM", "SAP_LEADER_SLEEPING", "SAP_BUST",
	"SAP_DIALOG_OVERRIDE", "SAP_TRANSFER", "SAP_CAUGHT_THIEF", "SAP_CRITICAL_HIT",
	"SAP_CRITICAL_MISS",
}

var equipSlotNames = map[uint32]string{
	1000: "Шлем",
	1001: "Кольцо 1",
	1002: "Кольцо 2",
	1003: "Медальон",
	1004: "Оружие",
	1005: "Щит / Левая рука",
	1006: "Броня",
	1007: "Перчатки",
	1008: "Сапоги",
}

// Opcodes действий (SAT_*)
const (
	satDialog              = 4   // op_value[0] = DialogID / LineID
	satChangeThisScriptTo  = 6   // op_value[0] = целевой ScriptID
	satCallScript          = 7   // op_value[0] = целевой ScriptID
	satSetPCQuestState     = 16  // op_value[0] = QuestID, op_value[1] = State
	satSetQuestGlobalState = 17  // op_value[0] = QuestID, op_value[1] = State
	satCreateObject        = 52  // op_value[0] = PrototypeID
	satCallScriptIn        = 54  // op_value[0] = целевой ScriptID
	satCallScriptAt        = 55  // op_value[0] = целевой ScriptID
	satCreateItem          = 66  // op_value[0] = PrototypeID
	satCallScriptEx        = 81  // op_value[0] = целевой ScriptID
	satChangeScript        = 99  // op_value[1] = целевой ScriptID
	satRemoveScriptCall    = 125 // op_value[0] = снимаемый ScriptID
	satDestroyItemNamed    = 126 // op_value[0] = PrototypeID
)

// Opcodes условий (SCT_*)
const (
	sctPCQuestState     = 6  // op_value[0] = QuestID, op_value[1] = State
	sctGlobalQuestState = 7  // op_value[0] = QuestID, op_value[1] = State
	sctObjHasItemNamed  = 17 // op_value[0] = PrototypeID
)

// Opcodes глобальных флагов и переменных (Global Flags & Global Variables).
// Действия SAT_SET_GLOBAL_FLAG / SAT_SET_GLOBAL_VAR применяются в блоках
// Then/Else; условия SCT_GLOBAL_FLAG / SCT_GLOBAL_VAR — в блоке Condition.
const (
	satSetGlobalFlag = 1 // SAT_SET_GLOBAL_FLAG: op_value[0] = FlagID, op_value[1] = State 0/1
	satSetGlobalVar  = 2 // SAT_SET_GLOBAL_VAR:  op_value[0] = VarID,  op_value[1] = Value
	sctGlobalFlag    = 1 // SCT_GLOBAL_FLAG:     op_value[0] = FlagID, op_value[1] = State 0/1
	sctGlobalVar     = 2 // SCT_GLOBAL_VAR:      op_value[0] = VarID,  op_value[1] = Value, op_value[2] = Operator
)

var actionOpcodeNames = map[uint32]string{
	1:   "SAT_SET_GLOBAL_FLAG",
	2:   "SAT_SET_GLOBAL_VAR",
	4:   "SAT_DIALOG",
	6:   "SAT_CHANGE_THIS_SCRIPT_TO_SCRIPT",
	7:   "SAT_CALL_SCRIPT",
	16:  "SAT_SET_PC_QUEST_STATE",
	17:  "SAT_SET_QUEST_GLOBAL_STATE",
	52:  "SAT_CREATE_OBJECT",
	54:  "SAT_CALL_SCRIPT_IN",
	55:  "SAT_CALL_SCRIPT_AT",
	66:  "SAT_CREATE_ITEM",
	81:  "SAT_CALL_SCRIPT_EX",
	99:  "SAT_CHANGE_SCRIPT",
	125: "SAT_REMOVE_SCRIPT_CALL",
	126: "SAT_DESTROY_ITEM_NAMED",
}

var conditionOpcodeNames = map[uint32]string{
	1:  "SCT_GLOBAL_FLAG",
	2:  "SCT_GLOBAL_VAR",
	6:  "SCT_PC_QUEST_STATE",
	7:  "SCT_GLOBAL_QUEST_STATE",
	17: "SCT_OBJ_HAS_ITEM_NAMED",
}

func opcodeName(opcode uint32, isCondition bool) string {
	if isCondition {
		if name, ok := conditionOpcodeNames[opcode]; ok {
			return name
		}
		return fmt.Sprintf("OPCODE_%d", opcode)
	}
	if name, ok := actionOpcodeNames[opcode]; ok {
		return name
	}
	return fmt.Sprintf("OPCODE_%d", opcode)
}

func isValidID(v uint32) bool {
	return v != 0 && v != 0xFFFFFFFF && v != 0xCCCCCCCC
}

// ---------------------------------------------------------------------------
// 2. ЕДИНЫЙ ПАРСЕР ДИАЛОГОВ (.dlg)
// ---------------------------------------------------------------------------

type dialogLine struct {
	ID         string
	TextMale   string
	TextFemale string
	IQ         string
	Conditions string
	Target     string
	Effects    string
}

func parseDialog(data []byte) []dialogLine {
	text := cp1252ToUTF8(data)
	var lines []dialogLine
	pos := 0

	for pos < len(text) {
		var fields [7]string
		fieldCount := 0
		fp := pos

		for fieldCount < 7 && fp < len(text) {
			trimmed := strings.TrimLeft(text[fp:], " \t\r\n")
			fp = len(text) - len(trimmed)
			if fp >= len(text) {
				break
			}
			if strings.HasPrefix(text[fp:], "//") {
				nl := strings.IndexByte(text[fp:], '\n')
				if nl < 0 {
					fp = len(text)
					break
				}
				fp += nl + 1
				continue
			}
			s := strings.IndexByte(text[fp:], '{')
			if s < 0 {
				fp = len(text)
				break
			}
			s += fp
			e := strings.IndexByte(text[s+1:], '}')
			if e < 0 {
				fp = len(text)
				break
			}
			e += s + 1
			fields[fieldCount] = text[s+1 : e]
			fieldCount++
			fp = e + 1
		}
		pos = fp
		if fieldCount < 5 {
			break
		}
		lines = append(lines, dialogLine{
			ID:         strings.TrimSpace(fields[0]),
			TextMale:   strings.TrimSpace(fields[1]),
			TextFemale: strings.TrimSpace(fields[2]),
			IQ:         strings.TrimSpace(fields[3]),
			Conditions: fields[4],
			Target:     strings.TrimSpace(fields[5]),
			Effects:    fields[6],
		})
	}
	return lines
}

// ---------------------------------------------------------------------------
// 3. СТРУКТУРЫ ДАННЫХ ДЛЯ ГРАФА СКРИПТОВ И ИНДЕКСА УПОМИНАНИЙ
// ---------------------------------------------------------------------------

type scriptEdge struct {
	fromFile   string
	fromID     uint32
	toID       uint32
	opcode     uint32
	operandIdx int
}

type dialogEdge struct {
	fromFile string
	fromID   uint32
	dialogID uint32
	opcode   uint32
}

type itemEdge struct {
	fromFile    string
	fromID      uint32
	protoID     uint32
	opcode      uint32
	isCondition bool
}

type questScriptMention struct {
	fromFile    string
	fromID      uint32
	questID     uint32
	state       int32
	opcode      uint32
	isCondition bool
}

type dialogQuestMention struct {
	dlgPath     string
	dialogID    uint32
	lineID      string
	lineText    string
	isCondition bool
	questID     uint32
	state       int32
}

// globalStateScriptMention — упоминание глобального флага (gf) или
// глобальной переменной (gv) в .scr файле: результат разбора опкодов
// SAT_SET_GLOBAL_FLAG / SAT_SET_GLOBAL_VAR / SCT_GLOBAL_FLAG /
// SCT_GLOBAL_VAR. Ключом в contentIndex.globalStateScriptRefs служит
// targetID (FlagID или VarID), внутри среза элементы различаются по kind.
type globalStateScriptMention struct {
	fromFile    string
	fromID      uint32
	kind        string // "gf" | "gv"
	targetID    uint32
	value       int32
	opcode      uint32
	isCondition bool
}

type globalStateDialogMention struct {
	dlgPath     string
	dialogID    uint32
	lineID      string
	lineText    string
	isCondition bool
	kind        string // "gf" | "gv"
	targetID    uint32
	operator    string
	value       int32
}

type globalStatePatchMention struct {
	guid     string
	kind     string // "gf" | "gv"
	targetID uint32
	lineText string
}

type objectRef struct {
	VFSPath    string
	GUID       string
	HasGUID    bool
	ProtoID    uint32
	ObjType    uint32
	TypeName   string
	ScriptSlot uint32
	Inherited  bool
}

type mesMention struct {
	VFSPath string
	ID      uint32
	Text    string
}

type scriptGraph struct {
	forward      map[uint32][]scriptEdge
	reverse      map[uint32][]scriptEdge
	dialogCalls  map[uint32][]dialogEdge
	itemMentions map[uint32][]itemEdge
	removeCalls  map[uint32][]scriptEdge
}

type contentIndex struct {
	scripts         map[uint32]string
	scriptDescs     map[uint32]string
	dialogs         map[uint32]string
	invenSources    map[uint32]string
	allObjects      []*gameObject
	objectsByGUID   map[string]*gameObject
	ownerByItemGUID map[string]*gameObject
	protosByID      map[uint32]gameObject
	resolveName     func(gameObject) string

	graph              *scriptGraph
	objectsByScriptID  map[uint32][]objectRef
	protoFileByID      map[uint32]string
	callersByDialogID  map[uint32][]dialogEdge
	speechByDialogID   map[uint32][]string
	rulesProtoMentions map[uint32][]mesMention

	questDescriptions map[uint32]string
	questScriptRefs   map[uint32][]questScriptMention
	dialogQuestRefs   map[uint32][]dialogQuestMention

	invenSourcesBuy    map[uint32]string
	keyNames           map[uint32]string
	dynamicNamesByGUID map[string][]string

	// Упоминания глобальных флагов (gf) и переменных (gv): ключом служит
	// ID флага/переменной (targetID), внутри среза элементы фильтруются
	// по полю kind ("gf" или "gv") при выводе.
	globalStateScriptRefs map[uint32][]globalStateScriptMention
	globalStateDialogRefs map[uint32][]globalStateDialogMention
	globalStatePatchRefs  map[uint32][]globalStatePatchMention
}

// ---------------------------------------------------------------------------
// 4. ПАРСИНГ .scr ФАЙЛОВ И ПОСТРОЕНИЕ ГРАФА
// ---------------------------------------------------------------------------

func parseScrFile(data []byte, scrPath string, scriptID uint32) (
	scriptCalls []scriptEdge, dialogCalls []dialogEdge, itemMentions []itemEdge,
	questMentions []questScriptMention, globalStateMentions []globalStateScriptMention, description string) {

	const headerSize = 64
	const recordSize = 132
	const blockSize = 44

	if len(data) < headerSize {
		return
	}

	descBytes := data[8:48]
	if nul := bytes.IndexByte(descBytes, 0); nul >= 0 {
		descBytes = descBytes[:nul]
	}
	description = strings.TrimSpace(cp1252ToUTF8(descBytes))

	lines := int(binary.LittleEndian.Uint32(data[52:56]))
	capacity := int(binary.LittleEndian.Uint32(data[56:60]))
	if lines < 0 || lines > capacity || capacity > 1<<20 {
		return
	}

	maxRecords := (len(data) - headerSize) / recordSize
	if lines > maxRecords {
		lines = maxRecords
	}

	for i := 0; i < lines; i++ {
		recOff := headerSize + i*recordSize
		for block := 0; block < 3; block++ {
			off := recOff + block*blockSize
			if off+blockSize > len(data) {
				break
			}
			opcode := binary.LittleEndian.Uint32(data[off : off+4])
			if opcode == 0 || !isValidID(opcode) {
				continue
			}
			isCondition := block == 0

			readVal := func(idx int) uint32 {
				return binary.LittleEndian.Uint32(data[off+12+idx*4 : off+16+idx*4])
			}

			switch {
			case !isCondition && (opcode == satChangeThisScriptTo ||
				opcode == satCallScript || opcode == satCallScriptIn ||
				opcode == satCallScriptAt || opcode == satCallScriptEx):
				callee := readVal(0)
				if isValidID(callee) {
					scriptCalls = append(scriptCalls, scriptEdge{
						fromFile: scrPath, fromID: scriptID,
						toID: callee, opcode: opcode, operandIdx: 0,
					})
				}

			case !isCondition && opcode == satChangeScript:
				callee := readVal(1)
				if isValidID(callee) {
					scriptCalls = append(scriptCalls, scriptEdge{
						fromFile: scrPath, fromID: scriptID,
						toID: callee, opcode: opcode, operandIdx: 1,
					})
				}

			case !isCondition && opcode == satRemoveScriptCall:
				target := readVal(0)
				if isValidID(target) {
					scriptCalls = append(scriptCalls, scriptEdge{
						fromFile: scrPath, fromID: scriptID,
						toID: target, opcode: opcode, operandIdx: 0,
					})
				}

			case !isCondition && opcode == satDialog:
				dlgID := readVal(0)
				if isValidID(dlgID) {
					dialogCalls = append(dialogCalls, dialogEdge{
						fromFile: scrPath, fromID: scriptID,
						dialogID: dlgID, opcode: opcode,
					})
				}

			case !isCondition && (opcode == satCreateObject || opcode == satCreateItem || opcode == satDestroyItemNamed):
				protoID := readVal(0)
				if isValidID(protoID) {
					itemMentions = append(itemMentions, itemEdge{
						fromFile: scrPath, fromID: scriptID,
						protoID: protoID, opcode: opcode, isCondition: false,
					})
				}

			case isCondition && opcode == sctObjHasItemNamed:
				protoID := readVal(0)
				if isValidID(protoID) {
					itemMentions = append(itemMentions, itemEdge{
						fromFile: scrPath, fromID: scriptID,
						protoID: protoID, opcode: opcode, isCondition: true,
					})
				}

			case !isCondition && (opcode == satSetPCQuestState || opcode == satSetQuestGlobalState):
				qid := readVal(0)
				if isValidID(qid) {
					questMentions = append(questMentions, questScriptMention{
						fromFile: scrPath, fromID: scriptID,
						questID: qid, state: int32(readVal(1)),
						opcode: opcode, isCondition: false,
					})
				}

			case isCondition && (opcode == sctPCQuestState || opcode == sctGlobalQuestState):
				qid := readVal(0)
				if isValidID(qid) {
					questMentions = append(questMentions, questScriptMention{
						fromFile: scrPath, fromID: scriptID,
						questID: qid, state: int32(readVal(1)),
						opcode: opcode, isCondition: true,
					})
				}

			case !isCondition && opcode == satSetGlobalFlag:
				flagID := readVal(0)
				if isValidID(flagID) {
					globalStateMentions = append(globalStateMentions, globalStateScriptMention{
						fromFile: scrPath, fromID: scriptID,
						kind: "gf", targetID: flagID, value: int32(readVal(1)),
						opcode: opcode, isCondition: false,
					})
				}

			case !isCondition && opcode == satSetGlobalVar:
				varID := readVal(0)
				if isValidID(varID) {
					globalStateMentions = append(globalStateMentions, globalStateScriptMention{
						fromFile: scrPath, fromID: scriptID,
						kind: "gv", targetID: varID, value: int32(readVal(1)),
						opcode: opcode, isCondition: false,
					})
				}

			case isCondition && opcode == sctGlobalFlag:
				flagID := readVal(0)
				if isValidID(flagID) {
					globalStateMentions = append(globalStateMentions, globalStateScriptMention{
						fromFile: scrPath, fromID: scriptID,
						kind: "gf", targetID: flagID, value: int32(readVal(1)),
						opcode: opcode, isCondition: true,
					})
				}

			case isCondition && opcode == sctGlobalVar:
				varID := readVal(0)
				if isValidID(varID) {
					globalStateMentions = append(globalStateMentions, globalStateScriptMention{
						fromFile: scrPath, fromID: scriptID,
						kind: "gv", targetID: varID, value: int32(readVal(1)),
						opcode: opcode, isCondition: true,
					})
				}
			}
		}
	}
	return
}

// ---------------------------------------------------------------------------
// 5. ЕДИНОЕ СЛИЯНИЕ СКРИПТОВ ПРОТОТИПА И ЭКЗЕМПЛЯРА
// ---------------------------------------------------------------------------

type scriptAttachment struct {
	Slot       uint32
	EventName  string
	ScriptID   uint32
	Flags      uint32
	Counters   [4]uint8
	ScriptFile string
	DialogFile string
	DialogLine string
	Inherited  bool
}

func resolveObjectScripts(obj gameObject, protos map[uint32]gameObject, idx *contentIndex, vfs *VFS) []scriptAttachment {
	merged := make(map[uint32]scriptAttachment)
	applyMap := func(src map[uint32][]byte, inherited bool) {
		for slot, raw := range src {
			if len(raw) < 12 {
				continue
			}
			flags := binary.LittleEndian.Uint32(raw[0:4])
			counters := binary.LittleEndian.Uint32(raw[4:8])
			scriptID := binary.LittleEndian.Uint32(raw[8:12])
			if scriptID == 0 || !isValidID(scriptID) {
				delete(merged, slot)
				continue
			}
			evName := fmt.Sprintf("SLOT_%d", slot)
			if int(slot) < len(attachmentNames) {
				evName = attachmentNames[slot]
			}
			att := scriptAttachment{
				Slot:      slot,
				EventName: evName,
				ScriptID:  scriptID,
				Flags:     flags,
				Counters: [4]uint8{
					uint8(counters),
					uint8(counters >> 8),
					uint8(counters >> 16),
					uint8(counters >> 24),
				},
				ScriptFile: idx.scripts[scriptID],
				Inherited:  inherited,
			}
			if vfs != nil && (slot == 9 || slot == 31) {
				if dlgPath, ok := idx.dialogs[scriptID]; ok {
					att.DialogFile = dlgPath
					att.DialogLine = peekDialogGreeting(vfs, dlgPath)
				}
			}
			merged[slot] = att
		}
	}
	if !obj.Prototype {
		if proto, ok := protos[obj.PrototypeID]; ok {
			applyMap(proto.Scripts, true)
		}
	}
	applyMap(obj.Scripts, obj.Prototype)
	res := make([]scriptAttachment, 0, len(merged))
	for _, att := range merged {
		res = append(res, att)
	}
	sort.Slice(res, func(i, j int) bool {
		return res[i].Slot < res[j].Slot
	})
	return res
}

// ---------------------------------------------------------------------------
// 6. ПОСТРОЕНИЕ ИНДЕКСА КОНТЕНТА (БЕЗ ДВОЙНОГО ЧТЕНИЯ КАРТ)
// ---------------------------------------------------------------------------

func buildContentIndex(vfs *VFS, protos map[uint32]gameObject,
	allObjects []*gameObject,
	objectsByGUID map[string]*gameObject,
	ownerByItemGUID map[string]*gameObject,
	resolver func(gameObject) string,
	descName func(uint32) string) *contentIndex {
	if protos == nil {
		protos = make(map[uint32]gameObject)
	}
	if objectsByGUID == nil {
		objectsByGUID = make(map[string]*gameObject)
	}
	if ownerByItemGUID == nil {
		ownerByItemGUID = make(map[string]*gameObject)
	}
	idx := &contentIndex{
		scripts:         make(map[uint32]string),
		scriptDescs:     make(map[uint32]string),
		dialogs:         make(map[uint32]string),
		invenSources:    make(map[uint32]string),
		allObjects:      allObjects,
		objectsByGUID:   objectsByGUID,
		ownerByItemGUID: ownerByItemGUID,
		protosByID:      protos,
		resolveName:     resolver,
		graph: &scriptGraph{
			forward:      make(map[uint32][]scriptEdge),
			reverse:      make(map[uint32][]scriptEdge),
			dialogCalls:  make(map[uint32][]dialogEdge),
			itemMentions: make(map[uint32][]itemEdge),
			removeCalls:  make(map[uint32][]scriptEdge),
		},
		objectsByScriptID:     make(map[uint32][]objectRef),
		protoFileByID:         make(map[uint32]string),
		callersByDialogID:     make(map[uint32][]dialogEdge),
		speechByDialogID:      make(map[uint32][]string),
		rulesProtoMentions:    make(map[uint32][]mesMention),
		questDescriptions:     make(map[uint32]string),
		questScriptRefs:       make(map[uint32][]questScriptMention),
		dialogQuestRefs:       make(map[uint32][]dialogQuestMention),
		invenSourcesBuy:       make(map[uint32]string),
		keyNames:              make(map[uint32]string),
		dynamicNamesByGUID:    make(map[string][]string),
		globalStateScriptRefs: make(map[uint32][]globalStateScriptMention),
		globalStateDialogRefs: make(map[uint32][]globalStateDialogMention),
		globalStatePatchRefs:  make(map[uint32][]globalStatePatchMention),
	}

	// 1. Индекс .scr и .dlg путей
	for path := range vfs.files {
		base := filepath.Base(path)
		if strings.HasPrefix(path, "scr/") && strings.HasSuffix(path, ".scr") {
			if id, ok := extractLeadingNumber(base); ok {
				idx.scripts[id] = path
			}
		} else if strings.HasPrefix(path, "dlg/") && strings.HasSuffix(path, ".dlg") {
			if id, ok := extractLeadingNumber(base); ok {
				idx.dialogs[id] = path
			}
		}
	}

	// 2. Парсинг всех .scr файлов
	for scriptID, scrPath := range idx.scripts {
		data, err := vfs.Read(scrPath)
		if err != nil {
			continue
		}
		calls, dlgCalls, itemEdges, questEdges, globalEdges, desc := parseScrFile(data, scrPath, scriptID)
		if desc != "" {
			idx.scriptDescs[scriptID] = desc
		}
		for _, e := range calls {
			idx.graph.forward[e.fromID] = append(idx.graph.forward[e.fromID], e)
			idx.graph.reverse[e.toID] = append(idx.graph.reverse[e.toID], e)
			if e.opcode == satRemoveScriptCall {
				idx.graph.removeCalls[e.toID] = append(idx.graph.removeCalls[e.toID], e)
			}
		}
		if len(dlgCalls) > 0 {
			idx.graph.dialogCalls[scriptID] = append(idx.graph.dialogCalls[scriptID], dlgCalls...)
			for _, d := range dlgCalls {
				idx.callersByDialogID[d.dialogID] = append(idx.callersByDialogID[d.dialogID], d)
			}
		}
		for _, ie := range itemEdges {
			idx.graph.itemMentions[ie.protoID] = append(idx.graph.itemMentions[ie.protoID], ie)
		}
		for _, qe := range questEdges {
			idx.questScriptRefs[qe.questID] = append(idx.questScriptRefs[qe.questID], qe)
		}
		for _, ge := range globalEdges {
			idx.globalStateScriptRefs[ge.targetID] = append(idx.globalStateScriptRefs[ge.targetID], ge)
		}
	}

	// 3. Индекс прототипов и обратный индекс объектов по ScriptID
	for id, proto := range protos {
		if proto.SourcePath != "" {
			idx.protoFileByID[id] = proto.SourcePath
		}
		typeName := "UNKNOWN"
		if int(proto.ObjectType) < len(typeNames) {
			typeName = typeNames[proto.ObjectType]
		}
		for slot, raw := range proto.Scripts {
			if len(raw) < 12 {
				continue
			}
			scriptID := binary.LittleEndian.Uint32(raw[8:12])
			if !isValidID(scriptID) {
				continue
			}
			idx.objectsByScriptID[scriptID] = append(idx.objectsByScriptID[scriptID], objectRef{
				VFSPath:    proto.SourcePath,
				ProtoID:    proto.PrototypeID,
				ObjType:    proto.ObjectType,
				TypeName:   typeName,
				ScriptSlot: slot,
				Inherited:  true,
			})
		}
	}
	for _, obj := range allObjects {
		typeName := "UNKNOWN"
		if int(obj.ObjectType) < len(typeNames) {
			typeName = typeNames[obj.ObjectType]
		}
		for slot, raw := range obj.Scripts {
			if len(raw) < 12 {
				continue
			}
			scriptID := binary.LittleEndian.Uint32(raw[8:12])
			if !isValidID(scriptID) {
				continue
			}
			idx.objectsByScriptID[scriptID] = append(idx.objectsByScriptID[scriptID], objectRef{
				VFSPath:    obj.SourcePath,
				GUID:       obj.GUID,
				HasGUID:    obj.HasGUID,
				ProtoID:    obj.PrototypeID,
				ObjType:    obj.ObjectType,
				TypeName:   typeName,
				ScriptSlot: slot,
			})
		}
	}

	// 4. Профильные .mes таблицы для PrototypeID.
	//
	// ВАЖНО: mes/description.mes и mes/item_effect.mes НЕ индексируются по
	// PrototypeID. Ключи этих словарей — это NameID / DescriptionID объектов,
	// а не номера прототипов, поэтому прямой поиск по ключу давал ложные
	// совпадения: у кастомного топора #6051 ("Doc Roberts' battle axe")
	// выводился встроенный слот 6051 словаря ("Fine Steel Dagger"). Имя
	// предмета корректно резолвится через NameID объекта/прототипа.
	//
	// rules/invensource.mes — ключ записи является номером прототипа, поэтому
	// прямой поиск по ключу корректен.
	if data, err := vfs.Read("rules/invensource.mes"); err == nil {
		for id, text := range parseMessages(data) {
			if text != "" {
				idx.rulesProtoMentions[id] = append(idx.rulesProtoMentions[id], mesMention{
					VFSPath: "rules/invensource.mes", ID: id, Text: text,
				})
			}
		}
	}
	// rules/schematic.mes — ключ строки является номером СХЕМЫ, а не прототипа,
	// поэтому прямой поиск по ключу давал ложные совпадения. Вместо этого
	// проверяем, встречается ли PrototypeID в правой части записи (в списке
	// ингредиентов или в результате схемы).
	if data, err := vfs.Read("rules/schematic.mes"); err == nil {
		for id, text := range parseMessages(data) {
			if text == "" {
				continue
			}
			seen := make(map[uint32]bool)
			for _, pid := range extractStandaloneNumbers(text) {
				if pid == 0 || seen[pid] {
					continue
				}
				// Ограничение по существующим прототипам отсекает
				// случайные числа (количества ингредиентов и т. п.).
				if _, isProto := protos[pid]; !isProto {
					continue
				}
				seen[pid] = true
				idx.rulesProtoMentions[pid] = append(idx.rulesProtoMentions[pid], mesMention{
					VFSPath: "rules/schematic.mes", ID: id, Text: text,
				})
			}
		}
	}

	// 5. rules/invensource.mes и rules/invensourcebuy.mes
	if data, err := vfs.Read("rules/invensource.mes"); err == nil {
		idx.invenSources = parseMessages(data)
	}
	for _, buyMes := range []string{"rules/invensourcebuy.mes", "oemes/invensourcebuy.mes"} {
		if data, err := vfs.Read(buyMes); err == nil {
			for id, text := range parseInvenSourceBuy(data) {
				if text != "" {
					idx.invenSourcesBuy[id] = text
				}
			}
		}
	}

	// 6. mes/gamekey.mes
	for _, keyMes := range []string{"mes/gamekey.mes", "oemes/gamekey.mes"} {
		if data, err := vfs.Read(keyMes); err == nil {
			for id, text := range parseMessages(data) {
				if text != "" {
					idx.keyNames[id] = text
				}
			}
		}
	}

	// 7. sound/speech/
	for path := range vfs.files {
		if !strings.HasPrefix(path, "sound/speech/") {
			continue
		}
		if id, ok := extractLeadingNumber(filepath.Base(path)); ok {
			idx.speechByDialogID[id] = append(idx.speechByDialogID[id], path)
		}
	}

	// 8. Квестовые .mes файлы
	for _, questMes := range []string{"mes/gamequestlog.mes", "oemes/gamequestlog.mes", "mes/gamequest.mes", "mes/quest_ext.mes", "rules/quest.mes"} {
		if data, err := vfs.Read(questMes); err == nil {
			for id, text := range parseMessages(data) {
				if text != "" {
					idx.questDescriptions[id] = text
				}
			}
		}
	}

	// 9. Сканирование .dlg файлов на упоминания квестов
	for dlgID, dlgPath := range idx.dialogs {
		if data, err := vfs.Read(dlgPath); err == nil {
			scanDialogForQuests(data, dlgPath, dlgID, idx.dialogQuestRefs)
		}
	}

	// 9b. Сканирование .dlg файлов на упоминания глобальных флагов (gf)
	// и глобальных переменных (gv). Распознаются как раздельные, так и
	// слитные формы (gf 42 == 1, gf42 != 0, gv 5 += 10 и т. п.).
	for dlgID, dlgPath := range idx.dialogs {
		if data, err := vfs.Read(dlgPath); err == nil {
			scanDialogForGlobalState(data, dlgPath, dlgID, idx.globalStateDialogRefs)
		}
	}

	// 9c. Сканирование rules/map.patch на упоминания глобальных флагов и
	// переменных в директивах патча. Каждая строка патча вида
	// "GUID: <attrs>" сканируется на токены gf/gv/global_flag/global_var;
	// найденные упоминания сохраняются с привязкой к GUID и полным текстом
	// директивы.
	if patchData, err := vfs.Read("rules/map.patch"); err == nil {
		scanMapPatchForGlobalState(patchData, idx.globalStatePatchRefs)
	}

	// 10. Сканирование .dlg файлов на команды kn/known_name для
	// динамических имён NPC. Многие сюжетные персонажи заспавнены на
	// карте под общим именем (например "Unique NPC"), а настоящее имя
	// присваивается им в эффектах диалога через команду kn <NameID>.
	// Разрешённые имена связываются с NPC через objectsByScriptID[dlgID]
	// (слоты 9 SAP_DIALOG и 31 SAP_DIALOG_OVERRIDE) и callersByDialogID.
	if descName != nil {
		for dlgID, dlgPath := range idx.dialogs {
			data, err := vfs.Read(dlgPath)
			if err != nil {
				continue
			}
			var dynNames []string
			for _, line := range parseDialog(data) {
				for _, nameID := range extractNameRefs(line.Effects) {
					name := descName(nameID)
					if name == "" {
						continue
					}
					found := false
					for _, e := range dynNames {
						if e == name {
							found = true
							break
						}
					}
					if !found {
						dynNames = append(dynNames, name)
					}
				}
			}
			if len(dynNames) == 0 {
				continue
			}
			// Сбор GUID NPC, связанных с этим диалогом.
			linkedGUIDs := make(map[string]bool)
			// Прямая привязка: NPC с этим диалогом в слоте 9 или 31.
			if refs, ok := idx.objectsByScriptID[dlgID]; ok {
				for _, ref := range refs {
					if ref.ObjType != 16 { // NPC
						continue
					}
					if ref.HasGUID && ref.GUID != "" {
						linkedGUIDs[ref.GUID] = true
					}
				}
			}
			// Транзитивная привязка: скрипты, вызывающие этот диалог
			// (satDialog), затем NPC с этими скриптами.
			for sid := range idx.relatedScriptsForDialog(dlgID) {
				if refs, ok := idx.objectsByScriptID[sid]; ok {
					for _, ref := range refs {
						if ref.ObjType != 16 {
							continue
						}
						if ref.HasGUID && ref.GUID != "" {
							linkedGUIDs[ref.GUID] = true
						}
					}
				}
			}
			// Привязываем динамические имена к найденным NPC.
			for guid := range linkedGUIDs {
				obj, ok := idx.objectsByGUID[guid]
				if !ok {
					continue
				}
				mainName := ""
				if idx.resolveName != nil {
					mainName = idx.resolveName(*obj)
				}
				for _, dname := range dynNames {
					if dname == mainName {
						continue
					}
					existing := idx.dynamicNamesByGUID[guid]
					found := false
					for _, e := range existing {
						if e == dname {
							found = true
							break
						}
					}
					if !found {
						idx.dynamicNamesByGUID[guid] = append(idx.dynamicNamesByGUID[guid], dname)
					}
				}
			}
		}
	}

	return idx
}

func extractLeadingNumber(filename string) (uint32, bool) {
	end := 0
	for end < len(filename) && filename[end] >= '0' && filename[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	n, err := strconv.ParseUint(filename[:end], 10, 32)
	return uint32(n), err == nil
}

// extractStandaloneNumbers извлекает все самостоятельные числа из текста
// (последовательности цифр, отделённые любыми нецифровыми символами).
// Используется для поиска PrototypeID в правой части записей rules/schematic.mes.
func extractStandaloneNumbers(text string) []uint32 {
	fields := strings.FieldsFunc(text, func(r rune) bool {
		return r < '0' || r > '9'
	})
	nums := make([]uint32, 0, len(fields))
	for _, f := range fields {
		if v, err := strconv.ParseUint(f, 10, 32); err == nil {
			nums = append(nums, uint32(v))
		}
	}
	return nums
}

func parseInvenSourceBuy(data []byte) map[uint32]string {
	text := cp1252ToUTF8(data)
	result := make(map[uint32]string)
	pos := 0
	for pos < len(text) {
		if strings.HasPrefix(text[pos:], "//") {
			nl := strings.IndexByte(text[pos:], '\n')
			if nl < 0 {
				break
			}
			pos += nl + 1
			continue
		}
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
		id, err := strconv.ParseUint(strings.TrimSpace(text[s1+1:e1]), 10, 32)
		if err != nil {
			pos = e1 + 1
			continue
		}
		s2 := strings.IndexByte(text[e1+1:], '{')
		if s2 < 0 {
			pos = e1 + 1
			continue
		}
		s2 += e1 + 1
		categoryName := strings.TrimSuffix(strings.TrimSpace(text[e1+1:s2]), ":")
		e2 := strings.IndexByte(text[s2+1:], '}')
		if e2 < 0 {
			pos = s2 + 1
			continue
		}
		e2 += s2 + 1
		result[uint32(id)] = categoryName + ": " + strings.TrimSpace(text[s2+1:e2])
		pos = e2 + 1
	}
	return result
}

func scanDialogForQuests(data []byte, dlgPath string, dlgID uint32, dialogQuestRefs map[uint32][]dialogQuestMention) {
	for _, line := range parseDialog(data) {
		lineText := line.TextMale
		if lineText == "" {
			lineText = line.TextFemale
		}
		for _, qr := range extractQuestRefs(line.Conditions) {
			dialogQuestRefs[qr.questID] = append(dialogQuestRefs[qr.questID], dialogQuestMention{
				dlgPath: dlgPath, dialogID: dlgID, lineID: line.ID,
				lineText: lineText, isCondition: true, questID: qr.questID, state: qr.state,
			})
		}
		for _, qr := range extractQuestRefs(line.Effects) {
			dialogQuestRefs[qr.questID] = append(dialogQuestRefs[qr.questID], dialogQuestMention{
				dlgPath: dlgPath, dialogID: dlgID, lineID: line.ID,
				lineText: lineText, isCondition: false, questID: qr.questID, state: qr.state,
			})
		}
	}
}

type questRef struct {
	questID uint32
	state   int32
}

func extractQuestRefs(text string) []questRef {
	var refs []questRef
	for _, part := range strings.FieldsFunc(text, func(r rune) bool {
		return r == ';' || r == '\n' || r == '\r'
	}) {
		part = strings.TrimSpace(part)
		if !strings.HasPrefix(part, "qu") {
			continue
		}
		rest := part[2:]
		if len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9' {
			part = "qu " + rest
		}
		part = strings.ReplaceAll(part, ",", " ")
		tokens := strings.Fields(part)
		if len(tokens) < 2 {
			continue
		}
		qid, err := strconv.ParseUint(tokens[1], 10, 32)
		if err != nil {
			continue
		}
		var state int32
		if len(tokens) >= 3 {
			switch tokens[2] {
			case "==", "!=", ">=", "<=", ">", "<":
				if len(tokens) >= 4 {
					if s, err := strconv.ParseInt(tokens[3], 10, 32); err == nil {
						state = int32(s)
					}
				}
			default:
				if s, err := strconv.ParseInt(tokens[2], 10, 32); err == nil {
					state = int32(s)
				}
			}
		}
		refs = append(refs, questRef{questID: uint32(qid), state: state})
	}
	return refs
}

// extractNameRefs извлекает NameID из команд kn <NameID> и
// known_name <NameID> в тексте эффектов реплики диалога. Разделители
// те же, что у extractQuestRefs: ";", "\n", "\r", а внутри команды
// запятые трактуются как пробелы.
func extractNameRefs(text string) []uint32 {
	var refs []uint32
	for _, part := range strings.FieldsFunc(text, func(r rune) bool {
		return r == ';' || r == '\n' || r == '\r'
	}) {
		part = strings.TrimSpace(part)
		// Нормализация слитной записи kn<NameID> без пробела (например
		// kn1045), аналогично qu1159 в extractQuestRefs. Без учёта регистра:
		// если part начинается с "kn" (но не "known_name") и сразу за ним
		// идёт цифра 0–9, вставляем пробел между "kn" и числом.
		if len(part) > 2 && strings.EqualFold(part[:2], "kn") &&
			!strings.HasPrefix(strings.ToLower(part), "known_name") &&
			part[2] >= '0' && part[2] <= '9' {
			part = part[:2] + " " + part[2:]
		}
		part = strings.ReplaceAll(part, ",", " ")
		tokens := strings.Fields(part)
		if len(tokens) < 2 {
			continue
		}
		cmd := strings.ToLower(tokens[0])
		if cmd != "kn" && cmd != "known_name" {
			continue
		}
		if id, err := strconv.ParseUint(tokens[1], 10, 32); err == nil {
			refs = append(refs, uint32(id))
		}
	}
	return refs
}

// globalStateRef — распознанное упоминание глобального флага или переменной
// в тексте условий/эффектов диалога или в директиве rules/map.patch.
type globalStateRef struct {
	kind     string // "gf" | "gv"
	targetID uint32
	operator string // "==", "!=", ">=", "<=", ">", "<", "=", "+=", "-=" или ""
	value    int32
}

// extractGlobalStateRefs извлекает упоминания глобальных флагов (gf) и
// глобальных переменных (gv) из текста условий/эффектов реплики диалога.
// Текст разделяется на инструкции по ';', '\n', '\r'; запятые внутри
// инструкции трактуются как пробелы. Распознаются как раздельные, так и
// слитные формы записи:
//
//   - "gf 42 == 1", "gf 42 != 0", "gf 42 1", "gf 42 = 1"
//   - "gf42 == 1", "gf42 1"
//   - "gv 5 == 100", "gv 5 += 10", "gv 5 -= 5", "gv 5 30"
//   - "gv5 == 30", "gv5 30"
//   - "global_flag 42 1", "global_var 5 30"
//
// Возвращается один globalStateRef на каждое распознанное упоминание.
func extractGlobalStateRefs(text string) []globalStateRef {
	var refs []globalStateRef
	for _, part := range strings.FieldsFunc(text, func(r rune) bool {
		return r == ';' || r == '\n' || r == '\r'
	}) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		refs = append(refs, parseGlobalStateStatement(part)...)
	}
	return refs
}

// parseGlobalStateStatement разбирает одну инструкцию (без разделителей
// ';' и '\n') и возвращает все упоминания gf/gv в ней. Поддерживаются
// префиксы {DQ}gf{DQ}/{DQ}gv{DQ} и их развёрнутые формы {DQ}global_flag{DQ}/{DQ}global_var{DQ},
// записанные как слитно с числом ({DQ}gf42{DQ}), так и раздельно ({DQ}gf 42{DQ}).
// Точные совпадения ({DQ}gf{DQ}, {DQ}gv{DQ}, {DQ}global_flag{DQ}, {DQ}global_var{DQ}) проверяются
// ПЕРЕД префиксными, чтобы корректно обработать случай, когда ID указан
// отдельным токеном.
func parseGlobalStateStatement(stmt string) []globalStateRef {
	stmt = strings.ReplaceAll(stmt, ",", " ")
	// Обработка слитной записи операторов без пробелов вокруг
	// (например gf42==1, gv5>=10, gf 42=1): перед токенизацией
	// обрамляем каждый оператор пробелами с обеих сторон, чтобы
	// strings.Fields корректно разбивал "gf42==1" на
	// ["gf42", "==", "1"].
	//
	// Простая последовательная замена strings.ReplaceAll НЕ работает:
	// замена "=" на " = " разбивает уже обрамлённое " == "
	// на "  =  =  ", превращая оператор "==" в два отдельных
	// "=". Поэтому используется двухфазная схема с
	// сентинель-маркерами: на первой фазе каждый оператор заменяется
	// на уникальный непечатаемый маркер, окружённый пробелами; на
	// второй фазе маркеры восстанавливаются обратно в операторы.
	// Маркеры не содержат символов операторов, поэтому перекрытие
	// невозможно. Двухсимвольные операторы обрабатываются ПЕРВЫМИ,
	// но из-за маркеров порядок внутри фазы уже не критичен.
	opSentinels := []struct{ op, sent string }{
		{"==", "\x01"}, {"!=", "\x02"},
		{">=", "\x03"}, {"<=", "\x04"},
		{"+=", "\x05"}, {"-=", "\x06"},
		{">", "\x07"}, {"<", "\x08"},
		{"=", "\x09"},
	}
	for _, e := range opSentinels {
		stmt = strings.ReplaceAll(stmt, e.op, " "+e.sent+" ")
	}
	for _, e := range opSentinels {
		stmt = strings.ReplaceAll(stmt, e.sent, e.op)
	}
	tokens := strings.Fields(stmt)
	var refs []globalStateRef
	for i := 0; i < len(tokens); i++ {
		tokLower := strings.ToLower(tokens[i])
		var kind, idStr string
		consumedID := 0
		switch {
		case tokLower == "gf" || tokLower == "global_flag":
			kind = "gf"
			if i+1 < len(tokens) {
				idStr = tokens[i+1]
				consumedID = 2
			}
		case tokLower == "gv" || tokLower == "global_var":
			kind = "gv"
			if i+1 < len(tokens) {
				idStr = tokens[i+1]
				consumedID = 2
			}
		// Слитная запись: префикс должен непосредственно
		// продолжаться цифрой 0-9 (gf42, gv5), иначе это случайное
		// слово (например, переменная "g_offset") и его нужно
		// пропустить. Развёрнутые формы global_flag/global_var
		// требуют цифры сразу после префикса по той же причине.
		case len(tokLower) > 2 && strings.HasPrefix(tokLower, "gf") &&
			tokLower[2] >= '0' && tokLower[2] <= '9':
			kind = "gf"
			idStr = tokens[i][2:]
			consumedID = 1
		case len(tokLower) > 2 && strings.HasPrefix(tokLower, "gv") &&
			tokLower[2] >= '0' && tokLower[2] <= '9':
			kind = "gv"
			idStr = tokens[i][2:]
			consumedID = 1
		case len(tokLower) > len("global_flag") && strings.HasPrefix(tokLower, "global_flag") &&
			tokLower[len("global_flag")] >= '0' && tokLower[len("global_flag")] <= '9':
			kind = "gf"
			idStr = tokens[i][len("global_flag"):]
			consumedID = 1
		case len(tokLower) > len("global_var") && strings.HasPrefix(tokLower, "global_var") &&
			tokLower[len("global_var")] >= '0' && tokLower[len("global_var")] <= '9':
			kind = "gv"
			idStr = tokens[i][len("global_var"):]
			consumedID = 1
		default:
			continue
		}
		if kind == "" || idStr == "" {
			continue
		}
		idStr = strings.TrimPrefix(idStr, "#")
		id, err := strconv.ParseUint(idStr, 10, 32)
		if err != nil {
			continue
		}
		op, val, opConsumed := readGlobalStateOpVal(tokens[i+consumedID:])
		refs = append(refs, globalStateRef{
			kind: kind, targetID: uint32(id),
			operator: op, value: val,
		})
		i += consumedID + opConsumed - 1
	}
	return refs
}

// readGlobalStateOpVal читает пару {DQ}оператор значение{DQ} или одиночное
// значение из начала среза токенов. Возвращает оператор, значение и
// количество потреблённых токенов.
func readGlobalStateOpVal(tokens []string) (string, int32, int) {
	if len(tokens) < 1 {
		return "", 0, 0
	}
	switch tokens[0] {
	case "==", "!=", ">=", "<=", ">", "<", "=", "+=", "-=":
		if len(tokens) >= 2 {
			if v, err := strconv.ParseInt(tokens[1], 10, 32); err == nil {
				return tokens[0], int32(v), 2
			}
		}
		return tokens[0], 0, 1
	}
	if v, err := strconv.ParseInt(tokens[0], 10, 32); err == nil {
		return "", int32(v), 1
	}
	return "", 0, 0
}

// scanDialogForGlobalState сканирует реплики диалога на упоминания
// глобальных флагов (gf) и глобальных переменных (gv) в условиях и
// эффектах. Найденные упоминания сохраняются в refs с ключом targetID.
func scanDialogForGlobalState(data []byte, dlgPath string, dlgID uint32, refs map[uint32][]globalStateDialogMention) {
	for _, line := range parseDialog(data) {
		lineText := line.TextMale
		if lineText == "" {
			lineText = line.TextFemale
		}
		for _, r := range extractGlobalStateRefs(line.Conditions) {
			refs[r.targetID] = append(refs[r.targetID], globalStateDialogMention{
				dlgPath: dlgPath, dialogID: dlgID, lineID: line.ID,
				lineText: lineText, isCondition: true,
				kind: r.kind, targetID: r.targetID,
				operator: r.operator, value: r.value,
			})
		}
		for _, r := range extractGlobalStateRefs(line.Effects) {
			refs[r.targetID] = append(refs[r.targetID], globalStateDialogMention{
				dlgPath: dlgPath, dialogID: dlgID, lineID: line.ID,
				lineText: lineText, isCondition: false,
				kind: r.kind, targetID: r.targetID,
				operator: r.operator, value: r.value,
			})
		}
	}
}

// scanMapPatchForGlobalState сканирует rules/map.patch на строки, содержащие
// упоминания глобальных флагов (gf/global_flag) или переменных (gv/global_var).
// Каждая строка патча имеет форму {DQ}GUID: <attrs>{DQ}; GUID нормализуется к
// каноническому виду G_xxxxxxxx-xxxx-... (с дефисами), а полная строка
// сохраняется в lineText.
func scanMapPatchForGlobalState(data []byte, refs map[uint32][]globalStatePatchMention) {
	text := cp1252ToUTF8(data)
	for _, line := range strings.Split(text, "\n") {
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
		for _, r := range extractGlobalStateRefs(attrs) {
			refs[r.targetID] = append(refs[r.targetID], globalStatePatchMention{
				guid:     normalizedGUID,
				kind:     r.kind,
				targetID: r.targetID,
				lineText: line,
			})
		}
	}
}

// ---------------------------------------------------------------------------
// 7. ОБХОД ГРАФА И СБОР ДЕТАЛЕЙ NPC
// ---------------------------------------------------------------------------

type transitiveScript struct {
	ScriptID uint32
	Path     []uint32
}

type transitiveDialog struct {
	DialogID   uint32
	ViaScripts []uint32
}

type npcDetails struct {
	NPCName           string
	NPCMap            string
	NPCProtoID        uint32
	NPCGUID           string
	NPCFlags          uint32
	DirectScripts     []scriptAttachment
	TransitiveCalled  []transitiveScript
	TransitiveCallers []transitiveScript
	DirectDialogs     []dialogEdge
	TransitiveDialogs []transitiveDialog
	InventorySource   uint32
	InvenSourceRule   string
	Items             []itemDetails
	vfs               *VFS
	idx               *contentIndex
}

type itemDetails struct {
	GUID        string
	Name        string
	SlotDesc    string
	Slot        uint32 // числовая ячейка (InvLocation): для группировки и вывода "ячейки: ..."
	Quantity    uint32
	ProtoID     uint32
	InstanceVFS string
	ProtoFile   string
	Scripts     []scriptAttachment
}

func (idx *contentIndex) bfsForward(startIDs []uint32) map[uint32][]uint32 {
	visited := make(map[uint32][]uint32)
	type node struct {
		id   uint32
		path []uint32
	}
	var queue []node
	for _, sid := range startIDs {
		if _, ok := visited[sid]; !ok {
			visited[sid] = []uint32{sid}
			queue = append(queue, node{sid, []uint32{sid}})
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, edge := range idx.graph.forward[cur.id] {
			if edge.opcode == satRemoveScriptCall {
				continue
			}
			callee := edge.toID
			if _, ok := visited[callee]; ok {
				continue
			}
			newPath := make([]uint32, len(cur.path)+1)
			copy(newPath, cur.path)
			newPath[len(cur.path)] = callee
			visited[callee] = newPath
			queue = append(queue, node{callee, newPath})
		}
	}
	return visited
}

func (idx *contentIndex) bfsReverse(startIDs []uint32) map[uint32][]uint32 {
	// Обратный обход: путь формируется ОТ внешнего триггера К скрипту NPC
	// (caller -> ... -> npcScript), поэтому при обнаружении вызывающего
	// скрипта он дописывается В НАЧАЛО пути.
	visited := make(map[uint32][]uint32)
	type node struct {
		id   uint32
		path []uint32
	}
	var queue []node
	for _, sid := range startIDs {
		if _, ok := visited[sid]; !ok {
			visited[sid] = []uint32{sid}
			queue = append(queue, node{sid, []uint32{sid}})
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, edge := range idx.graph.reverse[cur.id] {
			if edge.opcode == satRemoveScriptCall {
				continue
			}
			caller := edge.fromID
			if _, ok := visited[caller]; ok {
				continue
			}
			newPath := make([]uint32, len(cur.path)+1)
			newPath[0] = caller
			copy(newPath[1:], cur.path)
			visited[caller] = newPath
			queue = append(queue, node{caller, newPath})
		}
	}
	return visited
}

// relatedScriptsForDialog возвращает сам диалог, скрипты, непосредственно
// вызывающие его через SAT_DIALOG, и всех транзитивных вызывающих скриптов.
func (idx *contentIndex) relatedScriptsForDialog(dlgID uint32) map[uint32]bool {
	startIDs := []uint32{dlgID}
	for _, edge := range idx.callersByDialogID[dlgID] {
		startIDs = append(startIDs, edge.fromID)
	}

	related := make(map[uint32]bool)
	for sid := range idx.bfsReverse(startIDs) {
		related[sid] = true
	}
	return related
}

func (idx *contentIndex) inspectNPC(vfs *VFS, npc gameObject) npcDetails {
	var details npcDetails
	details.vfs = vfs
	details.idx = idx
	details.NPCProtoID = npc.PrototypeID
	details.NPCGUID = npc.GUID
	details.NPCMap = npc.MapName

	proto, hasProto := idx.protosByID[npc.PrototypeID]
	if npc.HasFlags {
		details.NPCFlags = npc.Flags
	} else if hasProto && proto.HasFlags {
		details.NPCFlags = proto.Flags
	}

	// 1. Прямые скрипты (с наследованием от прототипа)
	details.DirectScripts = resolveObjectScripts(npc, idx.protosByID, idx, vfs)
	for _, att := range details.DirectScripts {
		if (att.Slot == 9 || att.Slot == 31) && att.DialogFile != "" {
			details.DirectDialogs = append(details.DirectDialogs, dialogEdge{
				fromFile: att.ScriptFile,
				fromID:   att.ScriptID,
				dialogID: att.ScriptID,
				opcode:   satDialog,
			})
		}
	}

	// 2. Транзитивный поиск скриптов
	var directScriptIDs []uint32
	seen := make(map[uint32]bool)
	for _, att := range details.DirectScripts {
		if att.ScriptID != 0 && !seen[att.ScriptID] {
			directScriptIDs = append(directScriptIDs, att.ScriptID)
			seen[att.ScriptID] = true
		}
	}
	sort.Slice(directScriptIDs, func(i, j int) bool { return directScriptIDs[i] < directScriptIDs[j] })

	for sid, path := range idx.bfsForward(directScriptIDs) {
		if len(path) > 1 {
			details.TransitiveCalled = append(details.TransitiveCalled, transitiveScript{ScriptID: sid, Path: path})
		}
	}
	sort.Slice(details.TransitiveCalled, func(i, j int) bool {
		return details.TransitiveCalled[i].ScriptID < details.TransitiveCalled[j].ScriptID
	})

	for sid, path := range idx.bfsReverse(directScriptIDs) {
		if len(path) > 1 {
			details.TransitiveCallers = append(details.TransitiveCallers, transitiveScript{ScriptID: sid, Path: path})
		}
	}
	sort.Slice(details.TransitiveCallers, func(i, j int) bool {
		return details.TransitiveCallers[i].ScriptID < details.TransitiveCallers[j].ScriptID
	})

	// 3. Транзитивные диалоги
	transitiveDlgSeen := make(map[uint32]bool)
	isDirectDlg := func(dlgID uint32) bool {
		for _, dd := range details.DirectDialogs {
			if dd.dialogID == dlgID {
				return true
			}
		}
		return false
	}

	for _, ts := range details.TransitiveCalled {
		for _, de := range idx.graph.dialogCalls[ts.ScriptID] {
			if !transitiveDlgSeen[de.dialogID] && !isDirectDlg(de.dialogID) {
				transitiveDlgSeen[de.dialogID] = true
				details.TransitiveDialogs = append(details.TransitiveDialogs, transitiveDialog{
					DialogID: de.dialogID, ViaScripts: ts.Path,
				})
			}
		}
	}
	for _, sid := range directScriptIDs {
		for _, de := range idx.graph.dialogCalls[sid] {
			if !transitiveDlgSeen[de.dialogID] && !isDirectDlg(de.dialogID) {
				transitiveDlgSeen[de.dialogID] = true
				details.TransitiveDialogs = append(details.TransitiveDialogs, transitiveDialog{
					DialogID: de.dialogID, ViaScripts: []uint32{sid},
				})
			}
		}
	}
	sort.Slice(details.TransitiveDialogs, func(i, j int) bool {
		return details.TransitiveDialogs[i].DialogID < details.TransitiveDialogs[j].DialogID
	})

	// 4. Генератор инвентаря
	if npc.HasInvSource {
		details.InventorySource = npc.InventorySource
	} else if hasProto && proto.HasInvSource {
		details.InventorySource = proto.InventorySource
	}
	if details.InventorySource != 0 {
		details.InvenSourceRule = idx.invenSources[details.InventorySource]
	}

	// 5. Предметы инвентаря
	for _, itemGUID := range npc.InventoryGUIDs {
		itemObjPtr, exists := idx.objectsByGUID[itemGUID]
		var name, slotDesc string
		var protoID uint32
		var slotNum uint32
		var instanceVFS, protoFile string
		var qty uint32 = 1
		var itemScripts []scriptAttachment

		if !exists {
			name = fmt.Sprintf("<объект не найден в карте: %s>", itemGUID)
			slotDesc = "?"
		} else {
			itemObj := *itemObjPtr
			protoID = itemObj.PrototypeID
			name = itemGUID
			if idx.resolveName != nil {
				name = idx.resolveName(itemObj)
			}
			slot := itemObj.InvLocation
			if !itemObj.HasInvLoc {
				if itemProto, ok := idx.protosByID[itemObj.PrototypeID]; ok && itemProto.HasInvLoc {
					slot = itemProto.InvLocation
				}
			}
			slotNum = slot
			slotDesc = fmt.Sprintf("Рюкзак (ячейка %d)", slot)
			if slotName, ok := equipSlotNames[slot]; ok {
				slotDesc = "Экипировано: " + slotName
			}

			cleanGUID := strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(itemGUID, "G_"), "-", "_"))
			gMobPath := "maps/" + strings.ToLower(npc.MapName) + "/g_" + cleanGUID + ".mob"
			if vfs.Contains(gMobPath) {
				instanceVFS = gMobPath
			} else if itemObj.SourcePath != "" {
				instanceVFS = itemObj.SourcePath
			}

			protoFile = idx.protoFileByID[protoID]
			if itemObj.Quantity > 0 {
				qty = itemObj.Quantity
			}
			itemScripts = resolveObjectScripts(itemObj, idx.protosByID, idx, nil)
		}

		details.Items = append(details.Items, itemDetails{
			GUID:        itemGUID,
			Name:        name,
			SlotDesc:    slotDesc,
			Slot:        slotNum,
			Quantity:    qty,
			ProtoID:     protoID,
			InstanceVFS: instanceVFS,
			ProtoFile:   protoFile,
			Scripts:     itemScripts,
		})
	}

	return details
}

func peekDialogGreeting(vfs *VFS, dlgPath string) string {
	data, err := vfs.Read(dlgPath)
	if err != nil {
		return ""
	}
	for _, line := range parseDialog(data) {
		greeting := line.TextMale
		if greeting == "" {
			greeting = line.TextFemale
		}
		greeting = strings.ReplaceAll(greeting, "\n", " ")
		if len(greeting) >= 4 && !strings.HasSuffix(greeting, ":") {
			runes := []rune(greeting)
			if len(runes) > 75 {
				greeting = string(runes[:75]) + "..."
			}
			return greeting
		}
	}
	return ""
}

func getDialogLineText(vfs *VFS, dlgPath string, targetLineID uint32) string {
	data, err := vfs.Read(dlgPath)
	if err != nil {
		return ""
	}
	targetStr := strconv.FormatUint(uint64(targetLineID), 10)
	tryNext := targetLineID == 1
	attempts := 0
	const maxAttempts = 16

	for _, line := range parseDialog(data) {
		if line.ID != targetStr {
			continue
		}
		lineText := line.TextMale
		if lineText == "" {
			lineText = line.TextFemale
		}
		lineText = strings.ReplaceAll(lineText, "\n", " ")

		if len(lineText) < 4 || strings.HasSuffix(lineText, ":") {
			if tryNext && attempts < maxAttempts {
				attempts++
				if nextID, err := strconv.ParseUint(targetStr, 10, 32); err == nil {
					targetStr = strconv.FormatUint(nextID+1, 10)
					continue
				}
			}
			return "[технический маршрутизатор: " + lineText + "]"
		}

		runes := []rune(lineText)
		if len(runes) > 90 {
			lineText = string(runes[:90]) + "..."
		}
		return lineText
	}
	return ""
}

func (d *npcDetails) src(path string) string {
	if path == "" {
		return ""
	}
	return fmt.Sprintf(" [источник: %s]", d.vfs.SourceInfo(path))
}

func (d *npcDetails) scriptPath(scriptID uint32) string {
	if p, ok := d.idx.scripts[scriptID]; ok {
		return p
	}
	return fmt.Sprintf("<.scr #%d не найден>", scriptID)
}

func (d *npcDetails) dialogPath(dialogID uint32) string {
	if p, ok := d.idx.dialogs[dialogID]; ok {
		return p
	}
	return fmt.Sprintf("<.dlg #%d не найден>", dialogID)
}

func (d *npcDetails) formatChain(chain []uint32) string {
	parts := make([]string, len(chain))
	for i, sid := range chain {
		parts[i] = fmt.Sprintf("#%d", sid)
	}
	return strings.Join(parts, " -> ")
}

func (d *npcDetails) formatChainFiles(chain []uint32) string {
	parts := make([]string, len(chain))
	for i, sid := range chain {
		if p, ok := d.idx.scripts[sid]; ok {
			parts[i] = filepath.Base(p)
		} else {
			parts[i] = fmt.Sprintf("#%d", sid)
		}
	}
	return strings.Join(parts, " -> ")
}

// formatChainTagged печатает цепочку вызовов, помечая скрипты, принадлежащие
// самому NPC (прямые скрипты), тегом "[скрипт этого NPC]".
func (d *npcDetails) formatChainTagged(chain []uint32, ownScripts map[uint32]bool) string {
	parts := make([]string, len(chain))
	for i, sid := range chain {
		part := fmt.Sprintf("#%d", sid)
		if ownScripts[sid] {
			part += " [скрипт этого NPC]"
		}
		parts[i] = part
	}
	return strings.Join(parts, " -> ")
}

func printNPCDetails(d npcDetails) {
	vfs := d.vfs
	if vfs == nil {
		return
	}
	fmt.Printf("  obj_flags: %s\n", formatObjFlags(d.NPCFlags))

	// 5.2. Сокращение путей: путь к .mob-файлу экземпляра на карте NPC
	// (maps/<map>/g_...mob) сокращается до имени файла, так как имя карты
	// уже указано в шапке персонажа. Пути к файлам других карт не трогаем.
	shortenMobPath := func(p string) string {
		if p == "" {
			return p
		}
		if d.NPCMap != "" && strings.HasPrefix(p, "maps/"+d.NPCMap+"/") && strings.HasSuffix(p, ".mob") {
			return filepath.Base(p)
		}
		return p
	}
	if len(d.DirectScripts) > 0 {
		fmt.Println("  Прямые скрипты (SCRIPTS_IDX):")
		for _, s := range d.DirectScripts {
			origin := ""
			if s.Inherited {
				origin = " [из прототипа]"
			}
			scrPath := s.ScriptFile
			if scrPath == "" {
				scrPath = fmt.Sprintf("<.scr #%d не найден>", s.ScriptID)
			}
			fmt.Printf("    • %-26s (#%d) -> %s%s%s\n",
				s.EventName, s.ScriptID, scrPath, d.src(scrPath), origin)
			if desc, ok := d.idx.scriptDescs[s.ScriptID]; ok && desc != "" {
				descTrim := desc
				if len([]rune(descTrim)) > 80 {
					descTrim = string([]rune(descTrim)[:80]) + "..."
				}
				fmt.Printf("      └─ Описание: \"%s\"\n", descTrim)
			}
			if s.DialogFile != "" {
				greeting := ""
				if s.DialogLine != "" {
					greeting = fmt.Sprintf(" («%s»)", s.DialogLine)
				}
				fmt.Printf("      └─ Диалог: %s%s%s\n", s.DialogFile, d.src(s.DialogFile), greeting)
			}
		}
	}

	if len(d.TransitiveCalled) > 0 {
		fmt.Println("\n  Транзитивно вызываемые скрипты (прямой обход графа):")
		for _, ts := range d.TransitiveCalled {
			scrPath := d.scriptPath(ts.ScriptID)
			fmt.Printf("    • #%d %s%s\n", ts.ScriptID, scrPath, d.src(scrPath))
			if desc, ok := d.idx.scriptDescs[ts.ScriptID]; ok && desc != "" {
				descTrim := desc
				if len([]rune(descTrim)) > 80 {
					descTrim = string([]rune(descTrim)[:80]) + "..."
				}
				fmt.Printf("      └─ Описание: \"%s\"\n", descTrim)
			}
			fmt.Printf("      └─ цепочка: %s\n", d.formatChain(ts.Path))
			for _, de := range d.idx.graph.dialogCalls[ts.ScriptID] {
				dlgPath := d.dialogPath(de.dialogID)
				greeting := peekDialogGreeting(vfs, dlgPath)
				greetStr := ""
				if greeting != "" {
					greetStr = fmt.Sprintf(" («%s»)", greeting)
				}
				fmt.Printf("      └─ Диалог #%d: %s%s%s\n", de.dialogID, dlgPath, d.src(dlgPath), greetStr)
				fmt.Printf("         через: %s\n", d.formatChainFiles(ts.Path))
			}
		}
	}

	if len(d.TransitiveCallers) > 0 {
		fmt.Println("\n  Скрипты, вызывающие скрипты NPC (обратный обход графа):")
		// Скрипты, принадлежащие самому NPC, помечаются отдельным тегом,
		// чтобы не выглядели внешними вызывающими скриптами.
		ownScripts := make(map[uint32]bool)
		for _, s := range d.DirectScripts {
			ownScripts[s.ScriptID] = true
		}
		for _, ts := range d.TransitiveCallers {
			scrPath := d.scriptPath(ts.ScriptID)
			ownTag := ""
			if ownScripts[ts.ScriptID] {
				ownTag = " [скрипт этого NPC]"
			}
			fmt.Printf("    • #%d%s %s%s\n", ts.ScriptID, ownTag, scrPath, d.src(scrPath))
			if desc, ok := d.idx.scriptDescs[ts.ScriptID]; ok && desc != "" {
				descTrim := desc
				if len([]rune(descTrim)) > 80 {
					descTrim = string([]rune(descTrim)[:80]) + "..."
				}
				fmt.Printf("      └─ Описание: \"%s\"\n", descTrim)
			}
			fmt.Printf("      └─ цепочка (внешний триггер -> скрипт NPC): %s\n",
				d.formatChainTagged(ts.Path, ownScripts))
		}
	}

	allScriptIDs := make(map[uint32]bool)
	for _, s := range d.DirectScripts {
		allScriptIDs[s.ScriptID] = true
	}
	for _, ts := range d.TransitiveCalled {
		allScriptIDs[ts.ScriptID] = true
	}
	for _, ts := range d.TransitiveCallers {
		allScriptIDs[ts.ScriptID] = true
	}
	if len(allScriptIDs) > 0 {
		fmt.Println("\n  Упоминания скриптов:")
		var sortedIDs []uint32
		for sid := range allScriptIDs {
			sortedIDs = append(sortedIDs, sid)
		}
		sort.Slice(sortedIDs, func(i, j int) bool { return sortedIDs[i] < sortedIDs[j] })
		for _, sid := range sortedIDs {
			fmt.Printf("    [ScriptID #%d]\n", sid)
			scrPath := d.scriptPath(sid)
			if scrPath != "" && !strings.HasPrefix(scrPath, "<") {
				fmt.Printf("      Файл скрипта: %s%s\n", scrPath, d.src(scrPath))
			}
			if desc, ok := d.idx.scriptDescs[sid]; ok && desc != "" {
				descTrim := desc
				if len([]rune(descTrim)) > 80 {
					descTrim = string([]rune(descTrim)[:80]) + "..."
				}
				fmt.Printf("      Описание: \"%s\"\n", descTrim)
			}
			if callers, ok := d.idx.graph.reverse[sid]; ok {
				seen := make(map[string]bool)
				for _, e := range callers {
					key := e.fromFile + "|" + opcodeName(e.opcode, false)
					if seen[key] {
						continue
					}
					seen[key] = true
					if e.opcode == satRemoveScriptCall {
						fmt.Printf("      Снимается в: %s%s (%s)\n", e.fromFile, d.src(e.fromFile), opcodeName(e.opcode, false))
					} else {
						fmt.Printf("      Вызывается в: %s%s (%s)\n", e.fromFile, d.src(e.fromFile), opcodeName(e.opcode, false))
					}
				}
			}
			if refs, ok := d.idx.objectsByScriptID[sid]; ok {
				// 5.3. Привязка скрипта к самому NPC (obj.GUID) не
				// дублируется в этом разделе — она уже показана выше
				// в разделе "Прямые скрипты". Оставляем только внешние
				// привязки: другие NPC, сундуки, триггеры и прототипы.
				externalRefs := make([]objectRef, 0, len(refs))
				for _, ref := range refs {
					if ref.GUID != "" && ref.GUID == d.NPCGUID {
						continue
					}
					externalRefs = append(externalRefs, ref)
				}
				if len(externalRefs) > 0 {
					fmt.Printf("      Привязан к объектам (%d):\n", len(externalRefs))
					// Ограничение длинных списков: если скрипт привязан к десяткам
					// однотипных объектов (например, #1757 у Dock Worker), печатаем
					// только первые 5, остальное — одной строкой-подсказкой.
					const maxShownRefs = 5
					for i, ref := range externalRefs {
						if i >= maxShownRefs {
							fmt.Printf("        ... и ещё %d объектов (используйте -script %d для полного списка)\n",
								len(externalRefs)-maxShownRefs, sid)
							break
						}
						fmt.Printf("        • %s%s — %s (Proto #%d, Slot %d",
							shortenMobPath(ref.VFSPath), d.src(ref.VFSPath), ref.TypeName, ref.ProtoID, ref.ScriptSlot)
						if ref.HasGUID {
							fmt.Printf(", GUID: %s", ref.GUID)
						}
						if ref.Inherited {
							fmt.Print(" [прототип]")
						}
						fmt.Println(")")
					}
				}
			}
		}
	}

	var primaryDlgPath string
	for _, s := range d.DirectScripts {
		if (s.Slot == 9 || s.Slot == 31) && s.DialogFile != "" {
			primaryDlgPath = s.DialogFile
			break
		}
	}

	type lineCallInfo struct {
		scriptID   uint32
		scriptFile string
	}
	lineCallers := make(map[uint32][]lineCallInfo)
	for _, td := range d.TransitiveDialogs {
		if len(td.ViaScripts) == 0 {
			continue
		}
		callingSID := td.ViaScripts[len(td.ViaScripts)-1]
		scrFile := d.idx.scripts[callingSID]
		if scrFile == "" {
			scrFile = fmt.Sprintf("ScriptID #%d", callingSID)
		}
		lineCallers[td.DialogID] = append(lineCallers[td.DialogID], lineCallInfo{
			scriptID: callingSID, scriptFile: scrFile,
		})
	}
	// ВАЖНО: DirectDialogs (SAP_DIALOG) НЕ добавляются в lineCallers. У
	// SAP_DIALOG ScriptID — это номер ФАЙЛА диалога (например, #1280 ->
	// dlg/01280docroberts.dlg), а не номер реплики внутри .dlg. Файл диалога
	// NPC уже показан выше в строке "Файл диалога NPC", поэтому добавлять его
	// в список номеров реплик и искать для него текст реплики по номеру файла
	// нельзя — это давало ложное "Реплика #1280 — текст не найден в .dlg".
	if len(lineCallers) > 0 || primaryDlgPath != "" {
		fmt.Println("\n  Упоминания диалогов:")
		if primaryDlgPath != "" {
			fmt.Printf("    Файл диалога NPC: %s [источник: %s]\n",
				primaryDlgPath, vfs.SourceInfo(primaryDlgPath))
		}
		var sortedLineIDs []uint32
		for lid := range lineCallers {
			sortedLineIDs = append(sortedLineIDs, lid)
		}
		sort.Slice(sortedLineIDs, func(i, j int) bool { return sortedLineIDs[i] < sortedLineIDs[j] })
		for _, lid := range sortedLineIDs {
			callers := lineCallers[lid]
			seenScr := make(map[string]bool)
			var uniqueCallers []lineCallInfo
			for _, c := range callers {
				if !seenScr[c.scriptFile] {
					seenScr[c.scriptFile] = true
					uniqueCallers = append(uniqueCallers, c)
				}
			}
			if primaryDlgPath != "" {
				text := getDialogLineText(vfs, primaryDlgPath, lid)
				for _, uc := range uniqueCallers {
					if text != "" {
						fmt.Printf("    • Реплика #%d (вызывает: %s)\n", lid, uc.scriptFile)
						fmt.Printf("      └─ «%s»\n", text)
					} else {
						fmt.Printf("    • Реплика #%d (вызывает: %s) — текст не найден в .dlg\n", lid, uc.scriptFile)
					}
				}
			} else {
				for _, uc := range uniqueCallers {
					fmt.Printf("    • Реплика #%d (вызывает: %s) (файл .dlg для этого NPC не привязан)\n", lid, uc.scriptFile)
				}
			}
		}
	}

	if d.InventorySource != 0 {
		if d.InvenSourceRule != "" {
			rule := d.InvenSourceRule
			if len([]rune(rule)) > 80 {
				rule = string([]rune(rule)[:80]) + "..."
			}
			fmt.Printf("\n  Генератор лута (InvenSource #%d): %s\n", d.InventorySource, rule)
		} else {
			fmt.Printf("\n  Генератор лута: InvenSource #%d\n", d.InventorySource)
		}
	}

	if len(d.Items) > 0 {
		// 5.1. Группировка одинаковых предметов: экземпляры с одинаковыми
		// PrototypeID, именем и набором привязанных скриптов объединяются
		// в одну строку с количеством и списком ячеек.
		type itemGroup struct {
			items    []itemDetails
			slotNums []uint32
		}
		scriptSignature := func(it itemDetails) string {
			parts := make([]string, 0, len(it.Scripts))
			for _, sa := range it.Scripts {
				parts = append(parts, fmt.Sprintf("%d:%d:%v", sa.Slot, sa.ScriptID, sa.Inherited))
			}
			return strings.Join(parts, ",")
		}
		groups := make(map[string]*itemGroup)
		var groupOrder []string
		for _, it := range d.Items {
			key := fmt.Sprintf("%d|%s|%s", it.ProtoID, it.Name, scriptSignature(it))
			g, ok := groups[key]
			if !ok {
				g = &itemGroup{}
				groups[key] = g
				groupOrder = append(groupOrder, key)
			}
			g.items = append(g.items, it)
			g.slotNums = append(g.slotNums, it.Slot)
		}
		for _, g := range groups {
			sort.Slice(g.slotNums, func(i, j int) bool { return g.slotNums[i] < g.slotNums[j] })
		}

		// Общая часть вывода для предмета (совпадает у всех экземпляров группы).
		printItemCommon := func(it itemDetails) {
			if it.ProtoFile != "" {
				fmt.Printf("      Прототип: %s%s\n", it.ProtoFile, d.src(it.ProtoFile))
			}
			if mentions, ok := d.idx.rulesProtoMentions[it.ProtoID]; ok && len(mentions) > 0 {
				fmt.Printf("      В профильных таблицах (%d):\n", len(mentions))
				for _, m := range mentions {
					text := m.Text
					if len([]rune(text)) > 60 {
						text = string([]rune(text)[:60]) + "..."
					}
					fmt.Printf("        • %s%s (ID %d: \"%s\")\n", m.VFSPath, d.src(m.VFSPath), m.ID, text)
				}
			}
			if edges, ok := d.idx.graph.itemMentions[it.ProtoID]; ok && len(edges) > 0 {
				fmt.Printf("      В скриптах (%d):\n", len(edges))
				seen := make(map[string]bool)
				for _, ie := range edges {
					key := ie.fromFile + "|" + strconv.FormatUint(uint64(ie.opcode), 10)
					if seen[key] {
						continue
					}
					seen[key] = true
					opName := opcodeName(ie.opcode, ie.isCondition)
					blk := "Then/Else"
					if ie.isCondition {
						blk = "Condition"
					}
					fmt.Printf("        • %s%s (%s, блок %s, ScriptID #%d)\n",
						ie.fromFile, d.src(ie.fromFile), opName, blk, ie.fromID)
				}
			}
			if len(it.Scripts) > 0 {
				fmt.Printf("      Привязанные скрипты (%d):\n", len(it.Scripts))
				for _, sa := range it.Scripts {
					origin := ""
					if sa.Inherited {
						origin = " [из прототипа]"
					}
					scrPath := sa.ScriptFile
					if scrPath == "" {
						scrPath = fmt.Sprintf("<.scr #%d не найден>", sa.ScriptID)
					}
					fmt.Printf("        • [%s] ScriptID #%d -> %s%s%s",
						sa.EventName, sa.ScriptID, scrPath, d.src(scrPath), origin)
					if desc, ok := d.idx.scriptDescs[sa.ScriptID]; ok && desc != "" {
						descTrim := desc
						if len([]rune(descTrim)) > 70 {
							descTrim = string([]rune(descTrim)[:70]) + "..."
						}
						fmt.Printf(" (\"%s\")", descTrim)
					}
					fmt.Println()
				}
			}
		}

		fmt.Printf("\n  Инвентарь (%d шт.):\n", len(d.Items))
		for _, key := range groupOrder {
			g := groups[key]
			it := g.items[0]
			if len(g.items) == 1 {
				// Одиночный предмет — вывод как раньше.
				qtyStr := ""
				if it.Quantity > 1 {
					qtyStr = fmt.Sprintf(" (x%d)", it.Quantity)
				}
				fmt.Printf("    • %s%s — [%s] (Proto #%d, GUID: %s)\n",
					it.Name, qtyStr, it.SlotDesc, it.ProtoID, it.GUID)
				if it.InstanceVFS != "" {
					fmt.Printf("      Экземпляр: %s%s\n", shortenMobPath(it.InstanceVFS), d.src(it.InstanceVFS))
				}
				printItemCommon(it)
				continue
			}

			// Несколько одинаковых экземпляров — одна строка с количеством
			// и ячейками, GUID — компактной строкой ниже.
			slotStrs := make([]string, len(g.slotNums))
			for i, s := range g.slotNums {
				slotStrs[i] = strconv.FormatUint(uint64(s), 10)
			}
			fmt.Printf("    • %s (x%d, ячейки: %s) — [Proto #%d]\n",
				it.Name, len(g.items), strings.Join(slotStrs, ", "), it.ProtoID)
			guidStrs := make([]string, 0, len(g.items))
			for _, gi := range g.items {
				guid := gi.GUID
				if gi.Quantity > 1 {
					guid += fmt.Sprintf(" (x%d в стопке)", gi.Quantity)
				}
				guidStrs = append(guidStrs, guid)
			}
			fmt.Printf("      GUID: %s\n", strings.Join(guidStrs, ", "))
			printItemCommon(it)
		}
	}
}

// ---------------------------------------------------------------------------
// 8. РЕЖИМ ПОИСКА ПРЕДМЕТОВ (-item)
// ---------------------------------------------------------------------------

// tokenizeInvenSourceBody разбивает тело правила из rules/invensource.mes
// или rules/invensourcebuy.mes (текст после префикса "Имя категории:") на
// логические токены, корректно склеивая фрагменты, разделённые запятыми с
// пробелами вокруг них. Точка с запятой ';' трактуется как эквивалент
// запятой, поэтому "15 , 15205", "15, 15205", "15 ,15205" и "15;15205"
// дают один токен "15,15205".
//
// Каждый возвращённый токен представляет собой либо пару вида "X,Y"
// (например, "<chance>,<protoID>" из invensource.mes или
// "<price/coeff>,<protoID>" из invensourcebuy.mes), либо одиночное
// число/ключевое слово (например, "all" или отдельный protoID из
// invensourcebuy.mes).
func tokenizeInvenSourceBody(body string) []string {
	body = strings.ReplaceAll(body, ";", ",")
	rawTokens := strings.Fields(body)
	var result []string
	for _, tok := range rawTokens {
		if tok == "," {
			if len(result) > 0 {
				result[len(result)-1] += ","
			} else {
				result = append(result, ",")
			}
			continue
		}
		if len(result) > 0 {
			last := result[len(result)-1]
			if strings.HasSuffix(last, ",") || strings.HasPrefix(tok, ",") {
				result[len(result)-1] = last + tok
				continue
			}
		}
		result = append(result, tok)
	}
	return result
}

// invenSourceContainsProto проверяет, содержит ли правило из
// rules/invensource.mes указанный PrototypeID в качестве второй части пары
// вида "<chance>,<protoID>". Префикс названия категории до первого
// двоеточия отбрасывается; первый числовой диапазон "<minGold>,<maxGold>"
// (в invensource.mes он всегда идёт первым элементом после двоеточия)
// пропускается, поэтому суммы золота и значения chance не дают ложных
// совпадений с PrototypeID.
func invenSourceContainsProto(ruleText string, targetProtoID uint32) bool {
	body := ruleText
	if colon := strings.Index(ruleText, ":"); colon >= 0 {
		body = ruleText[colon+1:]
	}
	tokens := tokenizeInvenSourceBody(body)
	if len(tokens) == 0 {
		return false
	}
	// Пропускаем первый токен, если он выглядит как пара <minGold>,<maxGold>.
	startIdx := 0
	if strings.Contains(tokens[0], ",") {
		startIdx = 1
	}
	for i := startIdx; i < len(tokens); i++ {
		tok := tokens[i]
		comma := strings.Index(tok, ",")
		if comma < 0 {
			continue
		}
		secondStr := strings.TrimSpace(tok[comma+1:])
		if n, err := strconv.ParseUint(secondStr, 10, 32); err == nil && uint32(n) == targetProtoID {
			return true
		}
	}
	return false
}

// invenSourceBuyBuysAll проверяет, содержит ли правило из
// rules/invensourcebuy.mes ключевое слово "all" в качестве одного из
// токенов после двоеточия (то есть скупщик покупает вообще все предметы).
func invenSourceBuyBuysAll(ruleText string) bool {
	body := ruleText
	if colon := strings.Index(ruleText, ":"); colon >= 0 {
		body = ruleText[colon+1:]
	}
	for _, tok := range tokenizeInvenSourceBody(body) {
		if strings.ToLower(strings.TrimSpace(tok)) == "all" {
			return true
		}
	}
	return false
}

// invenSourceBuyContainsProto проверяет, содержит ли правило из
// rules/invensourcebuy.mes указанный PrototypeID. В отличие от
// invensource.mes, в invensourcebuy.mes после двоеточия могут идти:
//   - пары "<price/coeff>,<protoID>" — тогда проверяется второе число;
//   - одиночные protoID (без запятой) — тогда проверяется само число;
//   - ключевое слово "all" (обрабатывается отдельно через
//     invenSourceBuyBuysAll).
//
// Коэффициенты/цены из пар к protoID не приравниваются.
func invenSourceBuyContainsProto(ruleText string, targetProtoID uint32) bool {
	body := ruleText
	if colon := strings.Index(ruleText, ":"); colon >= 0 {
		body = ruleText[colon+1:]
	}
	for _, tok := range tokenizeInvenSourceBody(body) {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if comma := strings.Index(tok, ","); comma >= 0 {
			secondStr := strings.TrimSpace(tok[comma+1:])
			if n, err := strconv.ParseUint(secondStr, 10, 32); err == nil && uint32(n) == targetProtoID {
				return true
			}
			continue
		}
		if strings.ToLower(tok) == "all" {
			continue
		}
		if n, err := strconv.ParseUint(tok, 10, 32); err == nil && uint32(n) == targetProtoID {
			return true
		}
	}
	return false
}

func runItemSearch(vfs *VFS, idx *contentIndex, query string) {
	queryLower := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(query)), "#")
	queryNum, queryNumErr := strconv.ParseUint(queryLower, 10, 32)
	queryIsNumeric := queryNumErr == nil

	fmt.Printf("\nПоиск предметов: \"%s\"\n", query)
	fmt.Println(strings.Repeat("-", 90))

	type match struct {
		protoID          uint32
		name             string
		obj              gameObject
		protoNameMatches bool
	}
	var matches []match
	matchedProtoIDs := make(map[uint32]bool)

	for _, p := range idx.protosByID {
		if p.ObjectType < 5 || p.ObjectType > 14 {
			continue
		}
		name := idx.resolveName(p)
		matchByName := strings.Contains(strings.ToLower(name), queryLower)
		matchByID := queryIsNumeric && uint32(queryNum) == p.PrototypeID
		if matchByName || matchByID {
			matches = append(matches, match{protoID: p.PrototypeID, name: name, obj: p, protoNameMatches: matchByName})
			matchedProtoIDs[p.PrototypeID] = true
		}
	}

	for _, objPtr := range idx.allObjects {
		obj := *objPtr
		if obj.Prototype || obj.ObjectType < 5 || obj.ObjectType > 14 || matchedProtoIDs[obj.PrototypeID] {
			continue
		}
		name := idx.resolveName(obj)
		matchByName := strings.Contains(strings.ToLower(name), queryLower)
		matchByID := queryIsNumeric && uint32(queryNum) == obj.PrototypeID
		if matchByName || matchByID {
			protoNameMatches := false
			matchObj := obj
			if p, ok := idx.protosByID[obj.PrototypeID]; ok {
				matchObj = p
				protoNameMatches = strings.Contains(strings.ToLower(idx.resolveName(p)), queryLower)
			} else {
				protoNameMatches = matchByName
			}
			matches = append(matches, match{protoID: obj.PrototypeID, name: name, obj: matchObj, protoNameMatches: protoNameMatches})
			matchedProtoIDs[obj.PrototypeID] = true
		}
	}

	if len(matches) == 0 {
		fmt.Println("Предметы не найдены.")
		return
	}

	sort.Slice(matches, func(i, j int) bool { return matches[i].protoID < matches[j].protoID })

	for _, m := range matches {
		p := m.obj
		typeName := "UNKNOWN"
		if int(p.ObjectType) < len(typeNames) {
			typeName = typeNames[p.ObjectType]
		}
		protoFile := idx.protoFileByID[p.PrototypeID]
		protoName := idx.resolveName(p)
		fmt.Printf("\n=== %s (Proto #%d, %s) ===\n", m.name, p.PrototypeID, typeName)
		if protoFile != "" {
			fmt.Printf("  Прототип: %s [источник: %s]\n", protoFile, vfs.SourceInfo(protoFile))
		}
		// Проблема 1, пункт 3: при текстовом поиске совпадение может быть
		// только по имени конкретного экземпляра на карте, а не по имени
		// самого прототипа (!m.protoNameMatches). В этом случае в заголовке
		// показано реальное имя найденного предмета, а имя базового шаблона
		// .pro — другое; явно уточняем это, чтобы не подменять имя
		// универсального прототипа (например, #15085) именем экземпляра.
		if !queryIsNumeric && !m.protoNameMatches && protoName != "" && protoName != m.name {
			fmt.Printf("  Примечание: совпадение по имени экземпляра на карте; имя прототипа .pro: \"%s\"\n", protoName)
		}

		// Проблема 1, пункт 1: при текстовом поиске (!queryIsNumeric)
		// обязательно фильтруем экземпляры по их собственному разрешённому
		// имени — иначе выводятся все 60+ объектов универсального
		// прототипа (например, #15085), даже если их собственное имя не
		// совпадает с запросом.
		// Проблема 1, пункт 2: при числовом поиске (queryIsNumeric)
		// выводим ВСЕ экземпляры данного PrototypeID (без фильтра по имени).
		// Суффикс [как: "<instName>"] добавляется ВСЕГДА (и при текстовом, и
		// при числовом поиске), когда instName != "" && instName != m.name,
		// чтобы при текстовом поиске по общей подстроке (например "Artifact")
		// под одним универсальным прототипом были видны экземпляры с разными
		// именами, отличающимися от заголовка m.name.
		filterInstances := !queryIsNumeric
		fmt.Println("\n  Экземпляры в игровом мире:")
		groundCount, invCount := 0, 0
		anyInstanceShown := false
		for _, objPtr := range idx.allObjects {
			obj := *objPtr
			if obj.PrototypeID != p.PrototypeID || obj.Prototype {
				continue
			}
			instName := idx.resolveName(obj)
			if filterInstances {
				if !strings.Contains(strings.ToLower(instName), queryLower) {
					continue
				}
			}
			var instanceSuffix string
			if instName != "" && instName != m.name {
				instanceSuffix = fmt.Sprintf(" [как: \"%s\"]", instName)
			}
			anyInstanceShown = true
			if owner, hasOwner := idx.ownerByItemGUID[obj.GUID]; obj.HasGUID && hasOwner {
				invCount++
				ownerType := "NPC"
				if int(owner.ObjectType) < len(typeNames) {
					ownerType = typeNames[owner.ObjectType]
				}
				fmt.Printf("    • В инвентаре: %s (%s, Proto #%d, GUID: %s) — карта: %s, сектор: (%d, %d)%s\n",
					idx.resolveName(*owner), ownerType, owner.PrototypeID, owner.GUID,
					owner.MapName, owner.LocationX/64, owner.LocationY/64, instanceSuffix)
			} else {
				groundCount++
				guidInfo := "статический объект"
				if obj.HasGUID {
					guidInfo = "GUID: " + obj.GUID
				}
				fmt.Printf("    • На карте: %s, сектор: (%d, %d), тайл: (%d, %d), %s%s\n",
					obj.MapName, obj.LocationX/64, obj.LocationY/64,
					obj.LocationX, obj.LocationY, guidInfo, instanceSuffix)
			}
		}
		if groundCount == 0 && invCount == 0 {
			fmt.Println("    (экземпляры на картах не найдены)")
		}

		// Проблема 2, пункт 3: если прототип найден только из-за совпадения
		// имени самого .pro (m.protoNameMatches == true), но при текстовом
		// поиске ни один экземпляр на карте не совпал по имени, не выводим
		// ложные списки торговцев из InvenSource/InvenSourceBuy — это лишь
		// совпадение имени базового шаблона (как у Proto #15085 "Arbalah's
		// Artifact"), а реальные предметы у торговцев носят другие имена.
		// При числовом поиске списки выводятся всегда.
		suppressInvenSource := !queryIsNumeric && m.protoNameMatches && !anyInstanceShown
		if suppressInvenSource {
			fmt.Println("\n  (списки торговцев InvenSource/InvenSourceBuy скрыты: совпадение только по имени прототипа .pro, экземпляры на картах не найдены)")
			continue
		}

		for invSrcID, ruleText := range idx.invenSources {
			if ruleText == "" || !invenSourceContainsProto(ruleText, p.PrototypeID) {
				continue
			}
			ruleTrim := ruleText
			if len([]rune(ruleTrim)) > 80 {
				ruleTrim = string([]rune(ruleTrim)[:80]) + "..."
			}
			fmt.Printf("\n  InvenSource #%d: %s\n", invSrcID, ruleTrim)
			ownerCount := 0
			for _, objPtr := range idx.allObjects {
				if objPtr.HasInvSource && objPtr.InventorySource == invSrcID {
					ownerCount++
					objType := "NPC"
					if int(objPtr.ObjectType) < len(typeNames) {
						objType = typeNames[objPtr.ObjectType]
					}
					fmt.Printf("    Привязан к: %s (%s, Proto #%d) — карта: %s\n",
						idx.resolveName(*objPtr), objType, objPtr.PrototypeID, objPtr.MapName)
				}
			}
			if ownerCount == 0 {
				fmt.Println("    (объекты с этим InventorySource не найдены)")
			}
		}

		for buyID, buyRule := range idx.invenSourcesBuy {
			if buyRule == "" {
				continue
			}
			buysAll := invenSourceBuyBuysAll(buyRule)
			buysThisProto := invenSourceBuyContainsProto(buyRule, p.PrototypeID)
			if !buysAll && !buysThisProto {
				continue
			}
			catName := buyRule
			if sep := strings.Index(buyRule, ": "); sep >= 0 {
				catName = buyRule[:sep]
			}
			fmt.Printf("\n  InvenSourceBuy #%d (%s)\n", buyID, catName)
		}
	}
}

// ---------------------------------------------------------------------------
// 9. РЕЖИМ ПОИСКА КЛЮЧЕЙ И ЗАМКОВ (-key)
// ---------------------------------------------------------------------------

func runKeySearch(vfs *VFS, idx *contentIndex, query string) {
	queryLower := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(query)), "#")
	queryNum, queryNumErr := strconv.ParseUint(queryLower, 10, 32)
	queryIsNumeric := queryNumErr == nil

	fmt.Printf("\nПоиск ключей и замков: \"%s\"\n", query)
	fmt.Println(strings.Repeat("-", 90))

	type keyHit struct {
		Obj         *gameObject
		Name        string
		KeyID       uint32
		KeyName     string
		TypeName    string
		MatchReason string
	}
	var hits []keyHit

	matchKeyID := func(keyID uint32, reason string) (string, bool) {
		keyName := idx.keyNames[keyID]
		if queryIsNumeric {
			if uint32(queryNum) == keyID {
				return keyName, true
			}
			return keyName, false
		}
		if keyName != "" && strings.Contains(strings.ToLower(keyName), queryLower) {
			return keyName, true
		}
		return keyName, false
	}

	for _, objPtr := range idx.allObjects {
		obj := objPtr
		if !obj.HasKeyID {
			continue
		}
		if !isValidID(obj.KeyID) {
			continue
		}
		keyName, ok := matchKeyID(obj.KeyID, "key_id")
		if !ok {
			continue
		}
		typeName := "UNKNOWN"
		if int(obj.ObjectType) < len(typeNames) {
			typeName = typeNames[obj.ObjectType]
		}
		hits = append(hits, keyHit{
			Obj:         obj,
			Name:        idx.resolveName(*obj),
			KeyID:       obj.KeyID,
			KeyName:     keyName,
			TypeName:    typeName,
			MatchReason: "KeyID",
		})
	}

	matchedKeyIDs := make(map[uint32]bool)
	for _, h := range hits {
		matchedKeyIDs[h.KeyID] = true
	}
	var onlyMesKeys []uint32
	for keyID, keyName := range idx.keyNames {
		if matchedKeyIDs[keyID] {
			continue
		}
		if queryIsNumeric {
			if uint32(queryNum) != keyID {
				continue
			}
		} else if !strings.Contains(strings.ToLower(keyName), queryLower) {
			continue
		}
		onlyMesKeys = append(onlyMesKeys, keyID)
	}
	sort.Slice(onlyMesKeys, func(i, j int) bool { return onlyMesKeys[i] < onlyMesKeys[j] })

	if len(hits) == 0 && len(onlyMesKeys) == 0 {
		fmt.Println("Ключи и замки не найдены.")
		return
	}

	if len(hits) > 0 {
		sort.Slice(hits, func(i, j int) bool {
			if hits[i].KeyID != hits[j].KeyID {
				return hits[i].KeyID < hits[j].KeyID
			}
			return hits[i].Name < hits[j].Name
		})
		fmt.Println("\nОбъекты, использующие ключ/замок:")
		for _, h := range hits {
			fmt.Printf("  • %s — %s (KeyID: %d)\n", h.Name, h.TypeName, h.KeyID)
			if h.KeyName != "" {
				fmt.Printf("    └─ Ключ: \"%s\" (mes/gamekey.mes)\n", h.KeyName)
			}
			if h.Obj.MapName != "" {
				fmt.Printf("    └─ Карта: %s, сектор: (%d, %d), тайл: (%d, %d)\n",
					h.Obj.MapName, h.Obj.LocationX/64, h.Obj.LocationY/64,
					h.Obj.LocationX, h.Obj.LocationY)
			}
			if h.Obj.HasGUID {
				fmt.Printf("    └─ GUID: %s\n", h.Obj.GUID)
			}
			if h.Obj.SourcePath != "" {
				fmt.Printf("    └─ Источник: %s%s\n", h.Obj.SourcePath, dSrc(vfs, h.Obj.SourcePath))
			}
		}
	}

	if len(onlyMesKeys) > 0 {
		fmt.Println("\nКлючи, упомянутые только в mes/gamekey.mes (без привязки к объектам):")
		for _, keyID := range onlyMesKeys {
			fmt.Printf("  • KeyID %d: \"%s\"\n", keyID, idx.keyNames[keyID])
		}
	}
}

func dSrc(vfs *VFS, path string) string {
	if path == "" {
		return ""
	}
	return fmt.Sprintf(" [источник: %s]", vfs.SourceInfo(path))
}

// ---------------------------------------------------------------------------
// 10. РЕЖИМ ПОИСКА КВЕСТОВ (-quest)
// ---------------------------------------------------------------------------

func runQuestSearch(vfs *VFS, idx *contentIndex, query string) {
	queryLower := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(query)), "#")
	queryNum, queryNumErr := strconv.ParseUint(queryLower, 10, 32)
	queryIsNumeric := queryNumErr == nil

	fmt.Printf("\nПоиск квестов: \"%s\"\n", query)
	fmt.Println(strings.Repeat("-", 90))

	matchedQuestIDs := make(map[uint32]bool)

	for questID, text := range idx.questDescriptions {
		if queryIsNumeric {
			if uint32(queryNum) != questID {
				continue
			}
		} else if !strings.Contains(strings.ToLower(text), queryLower) {
			continue
		}
		matchedQuestIDs[questID] = true
	}

	for questID := range idx.questScriptRefs {
		if matchedQuestIDs[questID] {
			continue
		}
		if queryIsNumeric {
			if uint32(queryNum) != questID {
				continue
			}
		} else {
			if text, ok := idx.questDescriptions[questID]; ok {
				if !strings.Contains(strings.ToLower(text), queryLower) {
					continue
				}
			} else {
				continue
			}
		}
		matchedQuestIDs[questID] = true
	}

	for questID := range idx.dialogQuestRefs {
		if matchedQuestIDs[questID] {
			continue
		}
		if queryIsNumeric {
			if uint32(queryNum) != questID {
				continue
			}
		} else {
			if text, ok := idx.questDescriptions[questID]; ok {
				if !strings.Contains(strings.ToLower(text), queryLower) {
					continue
				}
			} else {
				continue
			}
		}
		matchedQuestIDs[questID] = true
	}

	if len(matchedQuestIDs) == 0 {
		fmt.Println("Квесты не найдены.")
		return
	}

	var sortedQuestIDs []uint32
	for qid := range matchedQuestIDs {
		sortedQuestIDs = append(sortedQuestIDs, qid)
	}
	sort.Slice(sortedQuestIDs, func(i, j int) bool { return sortedQuestIDs[i] < sortedQuestIDs[j] })

	for _, questID := range sortedQuestIDs {
		desc := idx.questDescriptions[questID]
		fmt.Printf("\n=== Квест #%d ===\n", questID)
		if desc != "" {
			descTrim := desc
			if len([]rune(descTrim)) > 200 {
				descTrim = string([]rune(descTrim)[:200]) + "..."
			}
			fmt.Printf("  Описание: \"%s\"\n", descTrim)
		} else {
			fmt.Println("  Описание: <не найдено в .mes>")
		}

		if refs, ok := idx.questScriptRefs[questID]; ok && len(refs) > 0 {
			fmt.Printf("\n  Упоминания в скриптах (%d):\n", len(refs))
			seen := make(map[string]bool)
			for _, r := range refs {
				key := r.fromFile + "|" + opcodeName(r.opcode, r.isCondition) + "|" + strconv.Itoa(int(r.state))
				if seen[key] {
					continue
				}
				seen[key] = true
				blk := "Then/Else"
				if r.isCondition {
					blk = "Condition"
				}
				fmt.Printf("    • %s%s (%s, блок %s, состояние %d, ScriptID #%d)\n",
					r.fromFile, dSrc(vfs, r.fromFile), opcodeName(r.opcode, r.isCondition),
					blk, r.state, r.fromID)
			}
		}

		if refs, ok := idx.dialogQuestRefs[questID]; ok && len(refs) > 0 {
			fmt.Printf("\n  Упоминания в диалогах (%d):\n", len(refs))
			seen := make(map[string]bool)
			for _, r := range refs {
				key := r.dlgPath + "|" + r.lineID + "|" + strconv.FormatBool(r.isCondition)
				if seen[key] {
					continue
				}
				seen[key] = true
				blk := "Эффект"
				if r.isCondition {
					blk = "Условие"
				}
				lineText := strings.ReplaceAll(r.lineText, "\n", " ")
				if len([]rune(lineText)) > 80 {
					lineText = string([]rune(lineText)[:80]) + "..."
				}
				fmt.Printf("    • %s%s (DialogID #%d, реплика %s, %s, состояние %d)\n",
					r.dlgPath, dSrc(vfs, r.dlgPath), r.dialogID, r.lineID, blk, r.state)
				if lineText != "" {
					fmt.Printf("      └─ «%s»\n", lineText)
				}
			}
		}

		npcRefs := make(map[string]bool)
		if refs, ok := idx.questScriptRefs[questID]; ok {
			for _, r := range refs {
				if objRefs, ok := idx.objectsByScriptID[r.fromID]; ok {
					for _, ref := range objRefs {
						if ref.ObjType != 16 {
							continue
						}
						key := ref.VFSPath + "|" + ref.GUID
						if npcRefs[key] {
							continue
						}
						npcRefs[key] = true
						var npcName string
						if obj, ok := idx.objectsByGUID[ref.GUID]; ok {
							npcName = idx.resolveName(*obj)
						} else if proto, ok := idx.protosByID[ref.ProtoID]; ok {
							npcName = idx.resolveName(proto) + " [прототип]"
						} else {
							npcName = fmt.Sprintf("Proto #%d", ref.ProtoID)
						}
						fmt.Printf("\n  Привязан к NPC: %s", npcName)
						if ref.HasGUID {
							fmt.Printf(" (GUID: %s)", ref.GUID)
						}
						fmt.Printf("\n    └─ через скрипт %s%s (Slot %d)\n",
							idx.scripts[r.fromID], dSrc(vfs, idx.scripts[r.fromID]), ref.ScriptSlot)
					}
				}
			}
		}

		// Дополнительно: NPC, привязанные к диалогам, меняющим стадию квеста.
		// В Arcanum DialogID совпадает со ScriptID в слоте 9 (SAP_DIALOG)
		// или 31 (SAP_DIALOG_OVERRIDE), поэтому объекты с этим ScriptID
		// — это NPC, чей диалог меняет стадию квеста. Также проверяем
		// вызывающие скрипты (callersByDialogID) и транзитивных вызывающих
		// (bfsReverse), чтобы найти NPC, у которых этот диалог запускается
		// через промежуточный скрипт.
		if dialogRefs, ok := idx.dialogQuestRefs[questID]; ok && len(dialogRefs) > 0 {
			dialogIDs := make(map[uint32]bool)
			for _, r := range dialogRefs {
				dialogIDs[r.dialogID] = true
			}
			for dlgID := range dialogIDs {
				// Сбор скриптов, связанных с этим диалогом: сам диалог как
				// ScriptID, прямые вызывающие и транзитивные вызывающие.
				relatedScripts := idx.relatedScriptsForDialog(dlgID)
				for sid := range relatedScripts {
					refs, ok := idx.objectsByScriptID[sid]
					if !ok {
						continue
					}
					for _, ref := range refs {
						if ref.ObjType != 16 {
							continue
						}
						key := ref.VFSPath + "|" + ref.GUID
						if npcRefs[key] {
							continue
						}
						npcRefs[key] = true
						var npcName string
						var npcMap string
						var secX, secY uint32
						if obj, ok := idx.objectsByGUID[ref.GUID]; ok {
							npcName = idx.resolveName(*obj)
							npcMap = obj.MapName
							secX = obj.LocationX / 64
							secY = obj.LocationY / 64
						} else if proto, ok := idx.protosByID[ref.ProtoID]; ok {
							npcName = idx.resolveName(proto) + " [прототип]"
						} else {
							npcName = fmt.Sprintf("Proto #%d", ref.ProtoID)
						}
						fmt.Printf("\n  Привязан к NPC: %s (GUID: %s)", npcName, ref.GUID)
						if npcMap != "" {
							fmt.Printf(" — карта: %s, сектор: (%d, %d)", npcMap, secX, secY)
						}
						if sid == dlgID {
							dlgPath := idx.dialogs[dlgID]
							if dlgPath == "" {
								dlgPath = fmt.Sprintf("<.dlg #%d не найден>", dlgID)
							}
							fmt.Printf("\n    └─ через диалог %s%s (DialogID #%d, Slot %d)\n",
								dlgPath, dSrc(vfs, dlgPath), dlgID, ref.ScriptSlot)
						} else {
							scrPath := idx.scripts[sid]
							if scrPath == "" {
								scrPath = fmt.Sprintf("<.scr #%d не найден>", sid)
							}
							fmt.Printf("\n    └─ через скрипт %s%s (ScriptID #%d, Slot %d, вызывает диалог #%d)\n",
								scrPath, dSrc(vfs, scrPath), sid, ref.ScriptSlot, dlgID)
						}
					}
				}
			}
		}
	}
}

// ---------------------------------------------------------------------------
// 11. РЕЖИМ ПОИСКА ДИАЛОГОВ (-dialog)
// ---------------------------------------------------------------------------

// runDialogSearch выполняет поиск диалогов по DialogID, имени .dlg-файла
// или подстроке в тексте реплик. Для каждого найденного диалога выводит
// совпавшие реплики, всех привязанных NPC и вызывающие скрипты.
func runDialogSearch(vfs *VFS, idx *contentIndex, query string) {
	queryTrim := strings.TrimSpace(query)
	queryLower := strings.ToLower(strings.TrimPrefix(queryTrim, "#"))
	queryNum, queryNumErr := strconv.ParseUint(queryLower, 10, 32)
	queryIsNumeric := queryNumErr == nil

	fmt.Printf("\nПоиск диалогов: \"%s\"\n", query)
	fmt.Println(strings.Repeat("-", 90))

	type dlgMatch struct {
		dialogID uint32
		dlgPath  string
		lines    []dialogLine
		matchBy  string
	}

	var matches []dlgMatch
	matchedIDs := make(map[uint32]bool)

	// 1. Точное совпадение по числовому DialogID.
	if queryIsNumeric {
		if dlgPath, ok := idx.dialogs[uint32(queryNum)]; ok {
			matches = append(matches, dlgMatch{
				dialogID: uint32(queryNum),
				dlgPath:  dlgPath,
				matchBy:  "DialogID",
			})
			matchedIDs[uint32(queryNum)] = true
		}
	}

	// 2. Поиск по имени файла и тексту реплик.
	for dlgID, dlgPath := range idx.dialogs {
		if matchedIDs[dlgID] {
			continue
		}
		matched := false
		var matchedLines []dialogLine

		if strings.Contains(strings.ToLower(filepath.Base(dlgPath)), queryLower) {
			matched = true
		}

		if !matched {
			data, err := vfs.Read(dlgPath)
			if err == nil {
				for _, line := range parseDialog(data) {
					lineText := line.TextMale
					if lineText == "" {
						lineText = line.TextFemale
					}
					if lineText != "" && strings.Contains(strings.ToLower(lineText), queryLower) {
						matchedLines = append(matchedLines, line)
						matched = true
					}
				}
			}
		}

		if matched {
			matches = append(matches, dlgMatch{
				dialogID: dlgID,
				dlgPath:  dlgPath,
				lines:    matchedLines,
				matchBy:  "имя/текст",
			})
			matchedIDs[dlgID] = true
		}
	}

	if len(matches) == 0 {
		fmt.Println("Диалоги не найдены.")
		return
	}

	sort.Slice(matches, func(i, j int) bool {
		return matches[i].dialogID < matches[j].dialogID
	})

	for _, m := range matches {
		fmt.Printf("\n=== Диалог #%d ===\n", m.dialogID)
		fmt.Printf("  Файл: %s [источник: %s]\n", m.dlgPath, vfs.SourceInfo(m.dlgPath))

		// Совпавшие реплики.
		if len(m.lines) > 0 {
			fmt.Printf("\n  Совпавшие реплики (%d):\n", len(m.lines))
			for _, line := range m.lines {
				lineText := line.TextMale
				if lineText == "" {
					lineText = line.TextFemale
				}
				lineText = strings.ReplaceAll(lineText, "\n", " ")
				if len([]rune(lineText)) > 100 {
					lineText = string([]rune(lineText)[:100]) + "..."
				}
				fmt.Printf("    • Реплика %s: \"%s\"\n", line.ID, lineText)
			}
		}

		// Привязанные NPC и вызывающие скрипты.
		npcRefs := make(map[string]bool)
		relatedScripts := idx.relatedScriptsForDialog(m.dialogID)

		for sid := range relatedScripts {
			refs, ok := idx.objectsByScriptID[sid]
			if !ok {
				continue
			}
			for _, ref := range refs {
				if ref.ObjType != 16 {
					continue
				}
				key := ref.VFSPath + "|" + ref.GUID
				if npcRefs[key] {
					continue
				}
				npcRefs[key] = true
				var npcName string
				var npcMap string
				var secX, secY uint32
				if obj, ok := idx.objectsByGUID[ref.GUID]; ok {
					npcName = idx.resolveName(*obj)
					npcMap = obj.MapName
					secX = obj.LocationX / 64
					secY = obj.LocationY / 64
				} else if proto, ok := idx.protosByID[ref.ProtoID]; ok {
					npcName = idx.resolveName(proto) + " [прототип]"
				} else {
					npcName = fmt.Sprintf("Proto #%d", ref.ProtoID)
				}
				fmt.Printf("\n  Привязан к NPC: %s (Proto #%d, GUID: %s)", npcName, ref.ProtoID, ref.GUID)
				if npcMap != "" {
					fmt.Printf(" — карта: %s, сектор: (%d, %d)", npcMap, secX, secY)
				}
				if sid == m.dialogID {
					slotName := fmt.Sprintf("SLOT_%d", ref.ScriptSlot)
					if int(ref.ScriptSlot) < len(attachmentNames) {
						slotName = attachmentNames[ref.ScriptSlot]
					}
					fmt.Printf("\n    └─ через слот %d (%s)\n", ref.ScriptSlot, slotName)
				} else {
					scrPath := idx.scripts[sid]
					if scrPath == "" {
						scrPath = fmt.Sprintf("<.scr #%d не найден>", sid)
					}
					fmt.Printf("\n    └─ через скрипт %s%s (ScriptID #%d, Slot %d)\n",
						scrPath, dSrc(vfs, scrPath), sid, ref.ScriptSlot)
				}
			}
		}

		// Вызывающие скрипты (даже без привязки к NPC).
		if callers, ok := idx.callersByDialogID[m.dialogID]; ok && len(callers) > 0 {
			fmt.Printf("\n  Вызывающие скрипты (%d):\n", len(callers))
			seen := make(map[string]bool)
			for _, ce := range callers {
				key := ce.fromFile + "|" + strconv.FormatUint(uint64(ce.fromID), 10)
				if seen[key] {
					continue
				}
				seen[key] = true
				fmt.Printf("    • %s%s (ScriptID #%d, %s)\n",
					ce.fromFile, dSrc(vfs, ce.fromFile), ce.fromID, opcodeName(ce.opcode, false))
			}
		}
	}
}

// ---------------------------------------------------------------------------
// 12. РЕЖИМ ПОИСКА ВСЕХ СКРИПТОВ В СЕКТОРЕ (-sector)
//     Использует единый пропатченный индекс idx.allObjects (.sec + .mob + бандл).
// ---------------------------------------------------------------------------

// sectorObjectSource — откуда взят объект сектора.
type sectorObjectSource int

const (
	secSource sectorObjectSource = iota
	mobSource
	bundleSource
)

func (s sectorObjectSource) String() string {
	switch s {
	case secSource:
		return ".sec"
	case mobSource:
		return ".mob"
	case bundleSource:
		return "бандл"
	default:
		return "?"
	}
}

// sectorObject — объект, привязанный к сектору, с пометкой источника.
type sectorObject struct {
	Obj    *gameObject
	Source sectorObjectSource
	Path   string
	// Count — количество слитых дубликатов. Для объектов с GUID всегда 1;
	// для статических объектов без GUID — число одинаковых экземпляров,
	// дедуплицированных по ключу (ObjectType, PrototypeID, LocationX,
	// LocationY, effectiveFlags, len(scripts)).
	Count int
}

// ofInInventory — эффективный флаг «объект лежит в инвентаре» (0x1000).
// Проверяется по obj_flags с учётом наследования из .pro-прототипа
// (OF_IN_INVENTORY / OF_PERSISTENT-наследование).
const ofInInventory = 0x1000

// effectiveObjFlags возвращает эффективные obj_flags объекта с учётом
// наследования из прототипа: если у экземпляра поле FLAGS не сериализовано,
// берутся флаги .pro-прототипа.
func effectiveObjFlags(obj *gameObject, protos map[uint32]gameObject) (uint32, bool) {
	if obj.HasFlags {
		return obj.Flags, true
	}
	if p, ok := protos[obj.PrototypeID]; ok && p.HasFlags {
		return p.Flags, true
	}
	return 0, false
}

// noGUIDKey — ключ дедупликации статических объектов без GUID.
type noGUIDKey struct {
	objType  uint32
	protoID  uint32
	x        uint32
	y        uint32
	flags    uint32
	hasFlags bool
	nScripts int
}

// collectSectorObjects собирает объекты сектора (sx, sy) исключительно из
// единого пропатченного индекса idx.allObjects, к которому уже применены
// рантайм-патчи rules/map.patch и построен индекс владельцев
// idx.ownerByItemGUID. Повторное чтение и парсинг .mob-файлов и бандла карты
// с диска НЕ выполняются:
//   - статические объекты .sec — записи idx.allObjects, чей SourcePath
//     совпадает с secPath запрошенного сектора;
//   - мобильные объекты (бандл карты и одиночные g_*.mob) — записи
//     idx.allObjects соответствующих источников;
//   - объекты процедурного шаблона ландшафта (terrain.tdf) — из свежеразобранного
//     sec, т.к. шаблонные сектора в индексе карт отсутствуют.
//
// Дубликаты по GUID устраняются в порядке приоритета: .mob > бандл > .sec.
// Объекты без GUID дедуплицируются по ключу (ObjectType, PrototypeID, LocationX,
// LocationY, effectiveFlags, len(scripts)); количество слитых дубликатов
// сохраняется в поле Count.
//
// Предметы, находящиеся внутри инвентаря NPC или контейнеров (эффективный
// флаг 0x1000 с учётом наследования из прототипа либо наличие владельца в
// idx.ownerByItemGUID), отфильтровываются; их количество возвращается вторым
// значением.
func collectSectorObjects(idx *contentIndex, mapName string, sx, sy uint32, sec secData, secPath string, isTemplate bool) ([]sectorObject, int) {
	byGUID := make(map[string]*sectorObject)
	noGUID := make(map[noGUIDKey]*sectorObject)
	hiddenInv := 0

	rank := func(s sectorObjectSource) int {
		switch s {
		case mobSource:
			return 3
		case bundleSource:
			return 2
		case secSource:
			return 1
		}
		return 0
	}

	addObj := func(obj *gameObject, src sectorObjectSource, path string) {
		// Определяем сектор объекта по LOCATION/64.
		objSX := obj.LocationX / 64
		objSY := obj.LocationY / 64
		if objSX != sx || objSY != sy {
			return
		}
		// Предметы в инвентаре NPC/контейнеров не являются объектами сектора.
		eflags, hasFlags := effectiveObjFlags(obj, idx.protosByID)
		if eflags&ofInInventory != 0 {
			hiddenInv++
			return
		}
		if _, owned := idx.ownerByItemGUID[obj.GUID]; owned {
			hiddenInv++
			return
		}
		if obj.HasGUID && obj.GUID != "" {
			if existing, ok := byGUID[obj.GUID]; ok {
				// Приоритет: .mob > бандл > .sec
				if rank(src) > rank(existing.Source) {
					existing.Obj = obj
					existing.Source = src
					existing.Path = path
				}
				return
			}
			byGUID[obj.GUID] = &sectorObject{Obj: obj, Source: src, Path: path, Count: 1}
			return
		}
		// Дедупликация статических объектов без GUID. Скрипты считаются через
		// resolveObjectScripts (с наследованием из .pro), чтобы объекты с разными
		// прототипными скриптами не склеивались в один дубликат.
		nScripts := len(resolveObjectScripts(*obj, idx.protosByID, idx, nil))
		key := noGUIDKey{
			objType:  obj.ObjectType,
			protoID:  obj.PrototypeID,
			x:        obj.LocationX,
			y:        obj.LocationY,
			flags:    eflags,
			hasFlags: hasFlags,
			nScripts: nScripts,
		}
		if existing, ok := noGUID[key]; ok {
			existing.Count++
			return
		}
		noGUID[key] = &sectorObject{Obj: obj, Source: src, Path: path, Count: 1}
	}

	bundlePath := mobileBundleName(mapName)

	// 1. Объекты процедурного шаблона ландшафта есть только в свежеразобранном sec.
	if isTemplate {
		for i := range sec.Objects {
			addObj(&sec.Objects[i], secSource, secPath)
		}
	}

	// 2. Статические объекты .sec и мобильные объекты карты — из единого индекса.
	for _, obj := range idx.allObjects {
		if obj.MapName != mapName {
			continue
		}
		if strings.HasSuffix(obj.SourcePath, ".sec") {
			// .sec-файлы других секторов той же карты не относятся к запрошенному.
			if !isTemplate && secPath != "" && obj.SourcePath == secPath {
				addObj(obj, secSource, obj.SourcePath)
			}
			continue
		}
		src := mobSource
		if obj.SourcePath == bundlePath {
			src = bundleSource
		}
		addObj(obj, src, obj.SourcePath)
	}

	// Собираем результат: сначала GUID-объекты, затем без GUID.
	var result []sectorObject
	for _, so := range byGUID {
		result = append(result, *so)
	}
	for _, so := range noGUID {
		result = append(result, *so)
	}
	sort.Slice(result, func(i, j int) bool {
		a, b := result[i].Obj, result[j].Obj
		if a.ObjectType != b.ObjectType {
			return a.ObjectType < b.ObjectType
		}
		if a.LocationX != b.LocationX {
			return a.LocationX < b.LocationX
		}
		if a.LocationY != b.LocationY {
			return a.LocationY < b.LocationY
		}
		return a.GUID < b.GUID
	})
	return result, hiddenInv
}

func runSectorScriptSearch(vfs *VFS, idx *contentIndex, query string) {
	query = strings.TrimSpace(query)
	fmt.Printf("\nПоиск скриптов в секторе: \"%s\"\n", query)
	fmt.Println(strings.Repeat("-", 90))

	if query == "" {
		fmt.Println("Пустой запрос. Используйте формат map_name:X,Y или map_name:SectorID")
		return
	}

	colonIdx := strings.LastIndex(query, ":")
	if colonIdx < 0 {
		fmt.Println("Неверный формат. Используйте map_name:X,Y или map_name:SectorID")
		return
	}
	mapName := strings.ToLower(strings.TrimSpace(query[:colonIdx]))
	coordPart := strings.TrimSpace(query[colonIdx+1:])

	var sx, sy uint32
	if strings.Contains(coordPart, ",") {
		parts := strings.SplitN(coordPart, ",", 2)
		x, err1 := strconv.ParseUint(strings.TrimSpace(parts[0]), 10, 32)
		y, err2 := strconv.ParseUint(strings.TrimSpace(parts[1]), 10, 32)
		if err1 != nil || err2 != nil {
			fmt.Println("Неверные координаты сектора. Ожидается X,Y (целые числа)")
			return
		}
		sx = uint32(x)
		sy = uint32(y)
	} else {
		sectorID, err := strconv.ParseUint(coordPart, 10, 64)
		if err != nil {
			fmt.Println("Неверный SectorID. Ожидается целое число")
			return
		}
		sx = uint32(sectorID & 0x3FFFFFF)
		sy = uint32(sectorID >> 26)
	}

	fmt.Printf("Карта: %s, сектор: (%d, %d)\n", mapName, sx, sy)
	fmt.Println(strings.Repeat("-", 90))

	sec, srcPath, isTemplate, err := readWorldSector(vfs, mapName, sx, sy)
	if err != nil {
		// .sec может отсутствовать (процедурный сектор без шаблона) —
		// но .mob/бандл всё равно стоит посмотреть.
		fmt.Printf("Предупреждение при чтении .sec: %v\n", err)
		sec = secData{}
		srcPath = ""
		isTemplate = false
	}

	if srcPath != "" {
		fmt.Printf("Источник данных .sec: %s%s\n", srcPath, dSrc(vfs, srcPath))
		if isTemplate {
			fmt.Println("(использован процедурный шаблон ландшафта)")
		}
		fmt.Printf("Версия формата .sec: 0x%X\n", sec.Version)
	} else {
		fmt.Println("Источник данных .sec: отсутствует (сектор без .sec-файла)")
	}

	// 1. Скрипт всего сектора
	if sec.SectorScript != nil {
		fmt.Println("\nСкрипт сектора:")
		scrPath := idx.scripts[sec.SectorScript.ScriptID]
		if scrPath == "" {
			scrPath = fmt.Sprintf("<.scr #%d не найден>", sec.SectorScript.ScriptID)
		}
		fmt.Printf("  • ScriptID #%d -> %s%s\n", sec.SectorScript.ScriptID, scrPath, dSrc(vfs, scrPath))
		if desc, ok := idx.scriptDescs[sec.SectorScript.ScriptID]; ok && desc != "" {
			descTrim := desc
			if len([]rune(descTrim)) > 100 {
				descTrim = string([]rune(descTrim)[:100]) + "..."
			}
			fmt.Printf("    └─ Описание: \"%s\"\n", descTrim)
		}
		fmt.Printf("    └─ Флаги: 0x%08X, счётчики: %v\n",
			sec.SectorScript.Flags, sec.SectorScript.Counters)
		for _, de := range idx.graph.dialogCalls[sec.SectorScript.ScriptID] {
			dlgPath := idx.dialogs[de.dialogID]
			if dlgPath == "" {
				dlgPath = fmt.Sprintf("<.dlg #%d не найден>", de.dialogID)
			}
			fmt.Printf("    └─ Диалог #%d: %s%s\n", de.dialogID, dlgPath, dSrc(vfs, dlgPath))
		}
	} else {
		fmt.Println("\nСкрипт сектора: отсутствует")
	}

	// 2. Тайловые скрипты
	if len(sec.TileScripts) > 0 {
		fmt.Printf("\nТайловые скрипты (%d):\n", len(sec.TileScripts))
		for _, ts := range sec.TileScripts {
			scrPath := idx.scripts[ts.ScriptID]
			if scrPath == "" {
				scrPath = fmt.Sprintf("<.scr #%d не найден>", ts.ScriptID)
			}
			fmt.Printf("  • Тайл (%d, %d) [idx %d] -> ScriptID #%d %s%s\n",
				ts.LocalX, ts.LocalY, ts.TileIndex, ts.ScriptID, scrPath, dSrc(vfs, scrPath))
			if desc, ok := idx.scriptDescs[ts.ScriptID]; ok && desc != "" {
				descTrim := desc
				if len([]rune(descTrim)) > 100 {
					descTrim = string([]rune(descTrim)[:100]) + "..."
				}
				fmt.Printf("    └─ Описание: \"%s\"\n", descTrim)
			}
			fmt.Printf("    └─ Флаги: 0x%08X, счётчики: %v\n", ts.Flags, ts.Counters)
			for _, de := range idx.graph.dialogCalls[ts.ScriptID] {
				dlgPath := idx.dialogs[de.dialogID]
				if dlgPath == "" {
					dlgPath = fmt.Sprintf("<.dlg #%d не найден>", de.dialogID)
				}
				fmt.Printf("    └─ Диалог #%d: %s%s\n", de.dialogID, dlgPath, dSrc(vfs, dlgPath))
			}
		}
	} else {
		fmt.Println("\nТайловые скрипты: отсутствуют")
	}

	// 3. Сбор объектов сектора из единого пропатченного индекса idx.allObjects
	// (повторное чтение .mob-файлов и бандла карты с диска не выполняется).
	sectorObjs, hiddenInv := collectSectorObjects(idx, mapName, sx, sy, sec, srcPath, isTemplate)

	// Статистика по источникам (с учётом слитых дубликатов).
	totalInstances := 0
	countBySrc := make(map[sectorObjectSource]int)
	for _, so := range sectorObjs {
		totalInstances += so.Count
		countBySrc[so.Source] += so.Count
	}
	fmt.Printf("\nОбъектов в секторе (по LOCATION/64): %d (уникальных: %d)", totalInstances, len(sectorObjs))
	if len(countBySrc) > 0 {
		var srcParts []string
		for _, src := range []sectorObjectSource{secSource, mobSource, bundleSource} {
			if n := countBySrc[src]; n > 0 {
				srcParts = append(srcParts, fmt.Sprintf("%s: %d", src, n))
			}
		}
		if len(srcParts) > 0 {
			fmt.Printf(" (%s)", strings.Join(srcParts, ", "))
		}
	}
	fmt.Println()
	if hiddenInv > 0 {
		fmt.Printf("Скрыто в инвентарях NPC/контейнеров (отфильтровано): %d\n", hiddenInv)
	}
	fmt.Println("Примечание: сектор мобильных объектов определён по LOCATION/64 —")
	fmt.Println("для CRITTER/PC это приближение, реальный сектор может отличаться.")

	// 4. Объекты со скриптами. Скрипты разрешаются через resolveObjectScripts,
	// чтобы скрипты, унаследованные из .pro-прототипа, не терялись: такие
	// объекты не попадают в список «без скриптов», а в выводе помечаются
	// как [из прототипа].
	type sectorScripts struct {
		so   sectorObject
		atts []scriptAttachment
	}
	var withScripts, withoutScripts []sectorScripts
	for _, so := range sectorObjs {
		atts := resolveObjectScripts(*so.Obj, idx.protosByID, idx, vfs)
		if len(atts) > 0 {
			withScripts = append(withScripts, sectorScripts{so: so, atts: atts})
		} else {
			withoutScripts = append(withoutScripts, sectorScripts{so: so, atts: atts})
		}
	}

	if len(withScripts) > 0 {
		fmt.Printf("\nОбъекты сектора со скриптами (%d):\n", len(withScripts))
		for _, ws := range withScripts {
			obj := ws.so.Obj
			name := "UNKNOWN"
			if idx.resolveName != nil {
				name = idx.resolveName(*obj)
			}
			typeName := "UNKNOWN"
			if int(obj.ObjectType) < len(typeNames) {
				typeName = typeNames[obj.ObjectType]
			}
			fmt.Printf("\n  • %s (%s, Proto #%d", name, typeName, obj.PrototypeID)
			if obj.HasGUID {
				fmt.Printf(", GUID: %s", obj.GUID)
			}
			if ws.so.Count > 1 {
				fmt.Printf(" ×%d", ws.so.Count)
			}
			fmt.Printf(") [источник: %s]\n", ws.so.Source)
			if ws.so.Path != "" {
				fmt.Printf("    └─ Файл: %s%s\n", ws.so.Path, dSrc(vfs, ws.so.Path))
			}
			if obj.HasFlags {
				fmt.Printf("    └─ obj_flags: %s\n", formatObjFlags(obj.Flags))
			}
			fmt.Printf("    └─ Тайл: (%d, %d), сектор: (%d, %d)\n",
				obj.LocationX, obj.LocationY, obj.LocationX/64, obj.LocationY/64)

			for _, att := range ws.atts {
				scrPath := att.ScriptFile
				if scrPath == "" {
					scrPath = fmt.Sprintf("<.scr #%d не найден>", att.ScriptID)
				}
				origin := ""
				if att.Inherited {
					origin = " [из прототипа]"
				}
				fmt.Printf("    • [%s] ScriptID #%d -> %s%s%s\n",
					att.EventName, att.ScriptID, scrPath, dSrc(vfs, scrPath), origin)
				if desc, ok := idx.scriptDescs[att.ScriptID]; ok && desc != "" {
					descTrim := desc
					if len([]rune(descTrim)) > 100 {
						descTrim = string([]rune(descTrim)[:100]) + "..."
					}
					fmt.Printf("      └─ Описание: \"%s\"\n", descTrim)
				}
				if (att.Slot == 9 || att.Slot == 31) && att.DialogFile != "" {
					greetStr := ""
					if att.DialogLine != "" {
						greetStr = fmt.Sprintf(" («%s»)", att.DialogLine)
					}
					fmt.Printf("      └─ Диалог: %s%s%s\n", att.DialogFile, dSrc(vfs, att.DialogFile), greetStr)
				}
			}
		}
	} else {
		fmt.Println("\nОбъекты сектора со скриптами: отсутствуют")
	}

	// 5. Объекты без скриптов: интерактивные сущности выводим детально,
	// массовый статический декор — компактной сводкой.
	if len(withoutScripts) > 0 {
		totalNoScripts := 0
		for _, ws := range withoutScripts {
			totalNoScripts += ws.so.Count
		}
		fmt.Printf("\nОбъекты сектора без скриптов (%d):\n", totalNoScripts)

		// Интерактивные и уникальные сущности: CONTAINER (2), PC (15),
		// NPC (16), TRAP (17) и любые объекты с InvenSource.
		isDetailed := func(obj *gameObject) bool {
			if obj.HasInvSource {
				return true
			}
			switch obj.ObjectType {
			case 2, 15, 16, 17: // CONTAINER, PC, NPC, TRAP
				return true
			}
			return false
		}

		// 5a. Детальный вывод интерактивных и уникальных сущностей.
		byType := make(map[uint32][]sectorScripts)
		for _, ws := range withoutScripts {
			if isDetailed(ws.so.Obj) {
				byType[ws.so.Obj.ObjectType] = append(byType[ws.so.Obj.ObjectType], ws)
			}
		}
		var typeOrder []uint32
		for t := range byType {
			typeOrder = append(typeOrder, t)
		}
		sort.Slice(typeOrder, func(i, j int) bool { return typeOrder[i] < typeOrder[j] })
		for _, t := range typeOrder {
			objs := byType[t]
			typeName := "UNKNOWN"
			if int(t) < len(typeNames) {
				typeName = typeNames[t]
			}
			groupCount := 0
			for _, ws := range objs {
				groupCount += ws.so.Count
			}
			fmt.Printf("\n  [%s] — %d шт.:\n", typeName, groupCount)
			for _, ws := range objs {
				obj := ws.so.Obj
				name := "UNKNOWN"
				if idx.resolveName != nil {
					name = idx.resolveName(*obj)
				}
				fmt.Printf("    • %s (Proto #%d", name, obj.PrototypeID)
				if obj.HasGUID {
					fmt.Printf(", GUID: %s", obj.GUID)
				}
				if ws.so.Count > 1 {
					fmt.Printf(" ×%d", ws.so.Count)
				}
				fmt.Printf(") [источник: %s]\n", ws.so.Source)
				if ws.so.Path != "" && ws.so.Source != secSource {
					fmt.Printf("      └─ Файл: %s%s\n", ws.so.Path, dSrc(vfs, ws.so.Path))
				}
				if obj.HasFlags {
					fmt.Printf("      └─ obj_flags: %s\n", formatObjFlags(obj.Flags))
				}
				fmt.Printf("      └─ Тайл: (%d, %d), сектор: (%d, %d)\n",
					obj.LocationX, obj.LocationY, obj.LocationX/64, obj.LocationY/64)
				if obj.HasInvSource {
					fmt.Printf("      └─ InvenSource #%d\n", obj.InventorySource)
				}
			}
		}

		// 5b. Сводная агрегация статического декора без скриптов,
		// сгруппированная по (ObjectType, PrototypeID, Name, Source)
		// с суммарным количеством слитых дубликатов.
		type summaryKey struct {
			objType uint32
			protoID uint32
			name    string
			src     sectorObjectSource
		}
		summary := make(map[summaryKey]int)
		var order []summaryKey
		for _, ws := range withoutScripts {
			if isDetailed(ws.so.Obj) {
				continue
			}
			obj := ws.so.Obj
			name := "UNKNOWN"
			if idx.resolveName != nil {
				name = idx.resolveName(*obj)
			}
			k := summaryKey{objType: obj.ObjectType, protoID: obj.PrototypeID, name: name, src: ws.so.Source}
			if _, ok := summary[k]; !ok {
				order = append(order, k)
			}
			summary[k] += ws.so.Count
		}
		sort.Slice(order, func(i, j int) bool {
			a, b := order[i], order[j]
			if a.objType != b.objType {
				return a.objType < b.objType
			}
			if a.protoID != b.protoID {
				return a.protoID < b.protoID
			}
			if a.name != b.name {
				return a.name < b.name
			}
			return a.src < b.src
		})
		if len(order) > 0 {
			fmt.Println("\n  Прочие объекты без скриптов (сводка по типу/прототипу/имени/источнику):")
			for _, k := range order {
				typeName := "UNKNOWN"
				if int(k.objType) < len(typeNames) {
					typeName = typeNames[k.objType]
				}
				fmt.Printf("    • [%s] %s (Proto #%d) [источник: %s] — %d шт.\n",
					typeName, k.name, k.protoID, k.src, summary[k])
			}
		}
	} else {
		fmt.Println("\nОбъекты сектора без скриптов: отсутствуют")
	}
}

// ---------------------------------------------------------------------------
// 13. РЕЖИМ ПОИСКА ГЛОБАЛЬНЫХ ФЛАГОВ И ПЕРЕМЕННЫХ (-gf)
// ---------------------------------------------------------------------------

// parseGlobalStateQuery разбирает аргумент флага -gf и определяет, какие
// секции (Global Flag и/или Global Variable) нужно вывести, а также ID цели.
//
// Поддерживаемые форматы:
//   - "42" или "#42"     — искать совпадения и среди gf, и среди gv;
//   - "gf42" или "gf 42" — фильтровать строго по глобальному флагу;
//   - "gv42" или "gv 42" — фильтровать строго по глобальной переменной.
func parseGlobalStateQuery(query string) (showGF, showGV bool, targetID uint32, ok bool) {
	q := strings.TrimSpace(query)
	if q == "" {
		return false, false, 0, false
	}
	lower := strings.ToLower(q)
	switch {
	case strings.HasPrefix(lower, "gf"):
		rest := strings.TrimSpace(q[2:])
		rest = strings.TrimPrefix(rest, "#")
		if id, err := strconv.ParseUint(rest, 10, 32); err == nil {
			return true, false, uint32(id), true
		}
	case strings.HasPrefix(lower, "gv"):
		rest := strings.TrimSpace(q[2:])
		rest = strings.TrimPrefix(rest, "#")
		if id, err := strconv.ParseUint(rest, 10, 32); err == nil {
			return false, true, uint32(id), true
		}
	default:
		rest := strings.TrimPrefix(q, "#")
		rest = strings.TrimSpace(rest)
		if id, err := strconv.ParseUint(rest, 10, 32); err == nil {
			return true, true, uint32(id), true
		}
	}
	return false, false, 0, false
}

// runGlobalFlagSearch выполняет поиск упоминаний глобального флага (gf) и/или
// глобальной переменной (gv) по ID. Выводит раздельные секции для gf и gv,
// внутри каждой — упоминания в скриптах, диалогах, rules/map.patch и список
// привязанных объектов/NPC с цепочками привязки.
func runGlobalFlagSearch(vfs *VFS, idx *contentIndex, query string) {
	q := strings.TrimSpace(query)
	fmt.Printf("\nПоиск глобальных флагов/переменных: \"%s\"\n", q)
	fmt.Println(strings.Repeat("-", 90))

	showGF, showGV, targetID, ok := parseGlobalStateQuery(q)
	if !ok {
		fmt.Println("Некорректный запрос. Используйте формат:")
		fmt.Println("  -gf 42        — поиск и по gf, и по gv с ID 42")
		fmt.Println("  -gf #42       — то же самое с префиксом #")
		fmt.Println("  -gf gf42      — строго по глобальному флагу #42")
		fmt.Println("  -gf gv 42     — строго по глобальной переменной #42")
		return
	}

	if showGF {
		printGlobalStateSection(vfs, idx, "gf", targetID)
	}
	if showGV {
		printGlobalStateSection(vfs, idx, "gv", targetID)
	}
}

// printGlobalStateSection выводит одну секцию (gf или gv) для заданного ID.
func printGlobalStateSection(vfs *VFS, idx *contentIndex, kind string, targetID uint32) {
	var kindTitle, kindWord string
	if kind == "gf" {
		kindTitle = "Global Flag"
		kindWord = "флага"
	} else {
		kindTitle = "Global Variable"
		kindWord = "переменной"
	}
	fmt.Printf("\n=== %s (%s #%d) ===\n", kindTitle, kind, targetID)

	// 1. Упоминания в скриптах (.scr)
	var scriptMentions []globalStateScriptMention
	for _, m := range idx.globalStateScriptRefs[targetID] {
		if m.kind == kind {
			scriptMentions = append(scriptMentions, m)
		}
	}
	if len(scriptMentions) > 0 {
		fmt.Printf("\n  Упоминания в скриптах (%d):\n", len(scriptMentions))
		seen := make(map[string]bool)
		for _, m := range scriptMentions {
			key := m.fromFile + "|" + opcodeName(m.opcode, m.isCondition) + "|" +
				strconv.FormatBool(m.isCondition) + "|" + strconv.Itoa(int(m.value))
			if seen[key] {
				continue
			}
			seen[key] = true
			blk := "Then/Else"
			if m.isCondition {
				blk = "Condition"
			}
			fmt.Printf("    • %s%s (%s, блок %s, значение %d, ScriptID #%d)\n",
				m.fromFile, dSrc(vfs, m.fromFile), opcodeName(m.opcode, m.isCondition),
				blk, m.value, m.fromID)
		}
	} else {
		fmt.Printf("\n  Упоминания %s в скриптах: не найдены\n", kindWord)
	}

	// 2. Упоминания в диалогах (.dlg)
	var dialogMentions []globalStateDialogMention
	for _, m := range idx.globalStateDialogRefs[targetID] {
		if m.kind == kind {
			dialogMentions = append(dialogMentions, m)
		}
	}
	if len(dialogMentions) > 0 {
		fmt.Printf("\n  Упоминания в диалогах (%d):\n", len(dialogMentions))
		seen := make(map[string]bool)
		for _, m := range dialogMentions {
			key := m.dlgPath + "|" + m.lineID + "|" +
				strconv.FormatBool(m.isCondition) + "|" +
				m.operator + "|" + strconv.Itoa(int(m.value))
			if seen[key] {
				continue
			}
			seen[key] = true
			blk := "Эффект"
			if m.isCondition {
				blk = "Условие"
			}
			lineText := strings.ReplaceAll(m.lineText, "\n", " ")
			if len([]rune(lineText)) > 80 {
				lineText = string([]rune(lineText)[:80]) + "..."
			}
			opStr := ""
			if m.operator != "" {
				opStr = fmt.Sprintf(", %s %d", m.operator, m.value)
			} else {
				opStr = fmt.Sprintf(", значение %d", m.value)
			}
			fmt.Printf("    • %s%s (DialogID #%d, реплика %s, %s%s)\n",
				m.dlgPath, dSrc(vfs, m.dlgPath), m.dialogID, m.lineID, blk, opStr)
			if lineText != "" {
				fmt.Printf("      └─ «%s»\n", lineText)
			}
		}
	} else {
		fmt.Printf("\n  Упоминания %s в диалогах: не найдены\n", kindWord)
	}

	// 3. Упоминания в rules/map.patch
	var patchMentions []globalStatePatchMention
	for _, m := range idx.globalStatePatchRefs[targetID] {
		if m.kind == kind {
			patchMentions = append(patchMentions, m)
		}
	}
	if len(patchMentions) > 0 {
		fmt.Printf("\n  Упоминания в rules/map.patch (%d):\n", len(patchMentions))
		seen := make(map[string]bool)
		for _, m := range patchMentions {
			key := m.guid + "|" + m.lineText
			if seen[key] {
				continue
			}
			seen[key] = true
			objName := ""
			if obj, ok := idx.objectsByGUID[m.guid]; ok && idx.resolveName != nil {
				objName = idx.resolveName(*obj)
			}
			guidLine := m.guid
			if objName != "" {
				guidLine += fmt.Sprintf(" (%s)", objName)
			}
			fmt.Printf("    • GUID: %s\n", guidLine)
			lineTrim := m.lineText
			if len([]rune(lineTrim)) > 120 {
				lineTrim = string([]rune(lineTrim)[:120]) + "..."
			}
			fmt.Printf("      └─ %s\n", lineTrim)
		}
	} else {
		fmt.Printf("\n  Упоминания %s в rules/map.patch: не найдены\n", kindWord)
	}

	// 4. Привязанные объекты и NPC (любого типа, не только NPC).
	// Собираем все ScriptID из упоминаний в скриптах и все DialogID из
	// упоминаний в диалогах, затем ищем объекты через objectsByScriptID,
	// callersByDialogID и транзитивный обратный обход bfsReverse.
	relatedScripts := make(map[uint32]bool)
	relatedDialogs := make(map[uint32]bool)
	for _, m := range scriptMentions {
		relatedScripts[m.fromID] = true
	}
	for _, m := range dialogMentions {
		relatedDialogs[m.dialogID] = true
	}
	// Транзитивный обратный обход для всех ScriptID, прямо
	// упомянутых в скриптах: находим родительские/вызывающие
	// скрипты в цепочке вызовов (satCallScript, satChangeScript и
	// др.), чтобы объекты, привязанные к ним, тоже попали в вывод.
	if len(scriptMentions) > 0 {
		scriptStartIDs := make([]uint32, 0, len(relatedScripts))
		for sid := range relatedScripts {
			scriptStartIDs = append(scriptStartIDs, sid)
		}
		reversePaths := idx.bfsReverse(scriptStartIDs)
		for sid := range reversePaths {
			relatedScripts[sid] = true
		}
	}
	for dlgID := range relatedDialogs {
		for sid := range idx.relatedScriptsForDialog(dlgID) {
			relatedScripts[sid] = true
		}
	}

	type globalStateAttachment struct {
		ref       objectRef
		viaScript uint32
		viaDialog bool
	}
	var attachments []globalStateAttachment
	printed := make(map[string]bool)
	for sid := range relatedScripts {
		refs, ok := idx.objectsByScriptID[sid]
		if !ok {
			continue
		}
		isDialog := relatedDialogs[sid]
		for _, ref := range refs {
			key := ref.VFSPath + "|" + ref.GUID + "|" +
				strconv.FormatUint(uint64(sid), 10) + "|" +
				strconv.FormatUint(uint64(ref.ScriptSlot), 10)
			if printed[key] {
				continue
			}
			printed[key] = true
			attachments = append(attachments, globalStateAttachment{
				ref:       ref,
				viaScript: sid,
				viaDialog: isDialog,
			})
		}
	}
	sort.Slice(attachments, func(i, j int) bool {
		a, b := attachments[i].ref, attachments[j].ref
		if a.GUID != b.GUID {
			return a.GUID < b.GUID
		}
		if a.VFSPath != b.VFSPath {
			return a.VFSPath < b.VFSPath
		}
		return a.ScriptSlot < b.ScriptSlot
	})

	if len(attachments) > 0 {
		fmt.Printf("\n  Привязанные объекты и NPC (%d):\n", len(attachments))
		for _, at := range attachments {
			ref := at.ref
			var objName, objMap string
			var secX, secY uint32
			if ref.HasGUID && ref.GUID != "" {
				if obj, ok := idx.objectsByGUID[ref.GUID]; ok && idx.resolveName != nil {
					objName = idx.resolveName(*obj)
					objMap = obj.MapName
					secX = obj.LocationX / 64
					secY = obj.LocationY / 64
				}
			}
			if objName == "" {
				if proto, ok := idx.protosByID[ref.ProtoID]; ok && idx.resolveName != nil {
					objName = idx.resolveName(proto) + " [прототип]"
				} else {
					objName = fmt.Sprintf("Proto #%d", ref.ProtoID)
				}
			}
			slotName := fmt.Sprintf("SLOT_%d", ref.ScriptSlot)
			if int(ref.ScriptSlot) < len(attachmentNames) {
				slotName = attachmentNames[ref.ScriptSlot]
			}
			origin := ""
			if ref.Inherited {
				origin = " [прототип]"
			}
			fmt.Printf("    • %s — %s (Proto #%d", objName, ref.TypeName, ref.ProtoID)
			if ref.HasGUID && ref.GUID != "" {
				fmt.Printf(", GUID: %s", ref.GUID)
			}
			if objMap != "" {
				fmt.Printf(", карта: %s, сектор: (%d, %d)", objMap, secX, secY)
			}
			fmt.Printf(", Slot %d (%s)%s)\n", ref.ScriptSlot, slotName, origin)
			if at.viaDialog {
				dlgPath := idx.dialogs[at.viaScript]
				if dlgPath == "" {
					dlgPath = fmt.Sprintf("<.dlg #%d не найден>", at.viaScript)
				}
				fmt.Printf("      └─ через диалог %s%s (DialogID #%d)\n",
					dlgPath, dSrc(vfs, dlgPath), at.viaScript)
			} else {
				scrPath := idx.scripts[at.viaScript]
				if scrPath == "" {
					scrPath = fmt.Sprintf("<.scr #%d не найден>", at.viaScript)
				}
				fmt.Printf("      └─ через скрипт %s%s (ScriptID #%d)\n",
					scrPath, dSrc(vfs, scrPath), at.viaScript)
			}
		}
	} else {
		fmt.Printf("\n  Привязанные объекты и NPC: не найдены\n")
	}
}

// ---------------------------------------------------------------------------
// 14. РЕЖИМ ПОИСКА КОНТЕЙНЕРОВ И ТАЙНИКОВ (-container)
// ---------------------------------------------------------------------------

// effectiveObjectKeyID возвращает KeyID экземпляра или его .pro-прототипа.
func effectiveObjectKeyID(obj gameObject, protos map[uint32]gameObject) (uint32, bool) {
	if obj.HasKeyID {
		return obj.KeyID, true
	}
	if proto, ok := protos[obj.PrototypeID]; ok && proto.HasKeyID {
		return proto.KeyID, true
	}
	return 0, false
}

// effectiveObjectLockDifficulty возвращает сложность замка с учётом наследования.
func effectiveObjectLockDifficulty(obj gameObject, protos map[uint32]gameObject) (uint32, bool) {
	if obj.HasLockDiff {
		return obj.LockDifficulty, true
	}
	if proto, ok := protos[obj.PrototypeID]; ok && proto.HasLockDiff {
		return proto.LockDifficulty, true
	}
	return 0, false
}

// effectiveObjectInventorySource возвращает InvenSource экземпляра или прототипа.
func effectiveObjectInventorySource(obj gameObject, protos map[uint32]gameObject) (uint32, bool) {
	if obj.HasInvSource {
		return obj.InventorySource, true
	}
	if proto, ok := protos[obj.PrototypeID]; ok && proto.HasInvSource {
		return proto.InventorySource, true
	}
	return 0, false
}

func containerObjectName(idx *contentIndex, obj gameObject) string {
	if idx.resolveName != nil {
		if name := strings.TrimSpace(idx.resolveName(obj)); name != "" {
			return name
		}
	}
	return fmt.Sprintf("<без имени, Proto #%d>", obj.PrototypeID)
}

func printContainerScripts(vfs *VFS, idx *contentIndex, obj gameObject, heading string) {
	scripts := resolveObjectScripts(obj, idx.protosByID, idx, vfs)
	if len(scripts) == 0 {
		return
	}
	fmt.Printf("\n  %s:\n", heading)
	for _, script := range scripts {
		origin := ""
		if script.Inherited {
			origin = " [из прототипа]"
		}
		path := script.ScriptFile
		if path == "" {
			path = fmt.Sprintf("<.scr #%d не найден>", script.ScriptID)
		}
		fmt.Printf("    • %-26s (#%d) -> %s%s%s\n",
			script.EventName, script.ScriptID, path, dSrc(vfs, script.ScriptFile), origin)
		if desc := idx.scriptDescs[script.ScriptID]; desc != "" {
			desc = strings.TrimSpace(desc)
			if len([]rune(desc)) > 100 {
				desc = string([]rune(desc)[:100]) + "..."
			}
			fmt.Printf("      └─ Описание: \"%s\"\n", desc)
		}
	}
}

func printContainerKeyLocations(idx *contentIndex, keyID uint32) {
	type keyLocation struct {
		obj   *gameObject
		name  string
		owner *gameObject
	}
	var keys []keyLocation
	seen := make(map[string]bool)
	for _, item := range idx.allObjects {
		if item == nil || item.Prototype || item.ObjectType != 11 {
			continue
		}
		itemKeyID, hasKeyID := effectiveObjectKeyID(*item, idx.protosByID)
		if !hasKeyID || itemKeyID != keyID {
			continue
		}
		if item.HasGUID && seen[item.GUID] {
			continue
		}
		if item.HasGUID {
			seen[item.GUID] = true
		}
		name := containerObjectName(idx, *item)
		var owner *gameObject
		if item.HasGUID {
			owner = idx.ownerByItemGUID[item.GUID]
		}
		keys = append(keys, keyLocation{obj: item, name: name, owner: owner})
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if (a.owner != nil) != (b.owner != nil) {
			return a.owner != nil
		}
		if a.obj.MapName != b.obj.MapName {
			return a.obj.MapName < b.obj.MapName
		}
		if a.obj.LocationX/64 != b.obj.LocationX/64 {
			return a.obj.LocationX/64 < b.obj.LocationX/64
		}
		if a.obj.LocationY/64 != b.obj.LocationY/64 {
			return a.obj.LocationY/64 < b.obj.LocationY/64
		}
		if a.name != b.name {
			return a.name < b.name
		}
		return a.obj.GUID < b.obj.GUID
	})
	fmt.Println("    Где находятся физические ключи:")
	if len(keys) == 0 {
		fmt.Println("      (физические экземпляры ключа в проиндексированном мире не найдены)")
		return
	}
	for _, key := range keys {
		if key.owner != nil {
			ownerType := "UNKNOWN"
			if int(key.owner.ObjectType) < len(typeNames) {
				ownerType = typeNames[key.owner.ObjectType]
			}
			fmt.Printf("      • %s (Proto #%d) — в инвентаре: %s (%s, Proto #%d), карта: %s, сектор: (%d, %d)\n",
				key.name, key.obj.PrototypeID, containerObjectName(idx, *key.owner),
				ownerType, key.owner.PrototypeID, key.owner.MapName,
				key.owner.LocationX/64, key.owner.LocationY/64)
		} else {
			guid := "без GUID"
			if key.obj.HasGUID {
				guid = key.obj.GUID
			}
			fmt.Printf("      • %s (Proto #%d, %s) — карта: %s, сектор: (%d, %d), тайл: (%d, %d)\n",
				key.name, key.obj.PrototypeID, guid, key.obj.MapName,
				key.obj.LocationX/64, key.obj.LocationY/64,
				key.obj.LocationX, key.obj.LocationY)
		}
	}
}

type containerInventoryGroup struct {
	protoID  uint32
	name     string
	quantity uint64
	guids    []string
	obj      *gameObject
}

func printContainerInventory(vfs *VFS, idx *contentIndex, container gameObject) {
	if len(container.InventoryGUIDs) == 0 {
		fmt.Println("\n  Содержимое инвентаря: (пусто или не сериализовано)")
		return
	}

	type groupKey struct {
		protoID uint32
		name    string
	}
	groups := make(map[groupKey]*containerInventoryGroup)
	var order []groupKey
	for _, guid := range container.InventoryGUIDs {
		item := idx.objectsByGUID[guid]
		if item == nil {
			key := groupKey{name: "<объект не найден: " + guid + ">"}
			group := groups[key]
			if group == nil {
				group = &containerInventoryGroup{name: key.name}
				groups[key] = group
				order = append(order, key)
			}
			if guid != "" {
				group.guids = append(group.guids, guid)
			}
			group.quantity++
			continue
		}

		name := containerObjectName(idx, *item)
		key := groupKey{protoID: item.PrototypeID, name: name}
		group := groups[key]
		if group == nil {
			group = &containerInventoryGroup{
				protoID: item.PrototypeID, name: name, obj: item,
			}
			groups[key] = group
			order = append(order, key)
		}
		if item.GUID != "" {
			group.guids = append(group.guids, item.GUID)
		}
		qty := uint64(item.Quantity)
		if qty == 0 {
			qty = 1
		}
		group.quantity += qty
	}

	// Стабильный вывод GUID независимо от порядка объектов в исходном индексе.
	for _, group := range groups {
		sort.Strings(group.guids)
	}
	sort.Slice(order, func(i, j int) bool {
		a, b := order[i], order[j]
		if a.protoID != b.protoID {
			return a.protoID < b.protoID
		}
		return a.name < b.name
	})

	fmt.Println("\n  Содержимое инвентаря:")
	for _, key := range order {
		group := groups[key]
		if group.obj == nil {
			fmt.Printf("    • %s (количество: %d)", group.name, group.quantity)
			if len(group.guids) == 1 {
				fmt.Printf(" [GUID: %s]", group.guids[0])
			}
			fmt.Println()
			if len(group.guids) > 1 {
				fmt.Printf("      GUID: %s\n", strings.Join(group.guids, ", "))
			}
			continue
		}

		fmt.Printf("    • %s (Proto #%d)", group.name, group.protoID)
		if group.quantity > 1 {
			fmt.Printf(" × %d", group.quantity)
		}
		if len(group.guids) == 1 {
			fmt.Printf(" [GUID: %s]", group.guids[0])
		}
		fmt.Println()
		if len(group.guids) > 1 {
			fmt.Printf("      GUID: %s\n", strings.Join(group.guids, ", "))
		}

		for _, script := range resolveObjectScripts(*group.obj, idx.protosByID, idx, vfs) {
			origin := ""
			if script.Inherited {
				origin = " [из прототипа]"
			}
			path := script.ScriptFile
			if path == "" {
				path = fmt.Sprintf("<.scr #%d не найден>", script.ScriptID)
			}
			fmt.Printf("      └─ %s (#%d) -> %s%s\n",
				script.EventName, script.ScriptID, path, origin)
			if desc := idx.scriptDescs[script.ScriptID]; desc != "" {
				desc = strings.TrimSpace(desc)
				if len([]rune(desc)) > 100 {
					desc = string([]rune(desc)[:100]) + "..."
				}
				fmt.Printf("         Описание: \"%s\"\n", desc)
			}
		}
	}
}

func runContainerSearch(vfs *VFS, idx *contentIndex, query string) {
	query = strings.TrimSpace(query)
	queryLower := strings.ToLower(query)

	fmt.Printf("\nПоиск контейнеров и тайников: \"%s\"\n", query)
	fmt.Println(strings.Repeat("-", 90))
	if query == "" {
		fmt.Println("Пустой запрос. Укажите имя, ProtoID, GUID, название карты или сектор в формате map_name:X,Y.")
		return
	}

	// Запрос с двоеточием трактуется как фильтр по карте и сектору.
	// Разделяем по последнему двоеточию, как в runSectorScriptSearch.
	sectorFilter := false
	var mapName string
	var sx, sy uint32
	if colonIdx := strings.LastIndex(query, ":"); colonIdx >= 0 {
		sectorFilter = true
		mapName = strings.ToLower(strings.TrimSpace(query[:colonIdx]))
		coordPart := strings.TrimSpace(query[colonIdx+1:])
		if mapName == "" || coordPart == "" {
			fmt.Println("Неверный формат сектора. Используйте map_name:X,Y или map_name:SectorID")
			return
		}

		if strings.Contains(coordPart, ",") {
			parts := strings.SplitN(coordPart, ",", 2)
			if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
				fmt.Println("Неверные координаты сектора. Ожидается X,Y (целые числа uint32)")
				return
			}
			x, errX := strconv.ParseUint(strings.TrimSpace(parts[0]), 10, 32)
			y, errY := strconv.ParseUint(strings.TrimSpace(parts[1]), 10, 32)
			if errX != nil || errY != nil {
				fmt.Println("Неверные координаты сектора. Ожидается X,Y (целые числа uint32)")
				return
			}
			sx, sy = uint32(x), uint32(y)
		} else {
			sectorID, err := strconv.ParseUint(coordPart, 10, 64)
			if err != nil {
				fmt.Println("Неверный SectorID. Ожидается целое число uint64")
				return
			}
			sx = uint32(sectorID & 0x3FFFFFF)
			sy = uint32(sectorID >> 26)
		}
		fmt.Printf("Фильтр сектора: карта %s, сектор (%d, %d)\n", mapName, sx, sy)
	}

	numericText := strings.TrimPrefix(query, "#")
	queryNum, queryNumErr := strconv.ParseUint(numericText, 10, 32)
	queryIsNumeric := queryNumErr == nil && !sectorFilter

	var hits []*gameObject
	for _, obj := range idx.allObjects {
		if obj == nil || obj.Prototype || obj.ObjectType != 2 {
			continue
		}

		if sectorFilter {
			if !strings.EqualFold(obj.MapName, mapName) ||
				obj.LocationX/64 != sx || obj.LocationY/64 != sy {
				continue
			}
			hits = append(hits, obj)
			continue
		}

		name := containerObjectName(idx, *obj)
		effectiveKeyID, hasKeyID := effectiveObjectKeyID(*obj, idx.protosByID)
		effectiveInvSource, hasInvSource := effectiveObjectInventorySource(*obj, idx.protosByID)
		matchByID := queryIsNumeric && (obj.PrototypeID == uint32(queryNum) ||
			(hasKeyID && effectiveKeyID == uint32(queryNum)) ||
			(hasInvSource && effectiveInvSource == uint32(queryNum)))
		matchByGUID := obj.HasGUID && strings.Contains(strings.ToLower(obj.GUID), queryLower)
		matchByNameOrMap := strings.Contains(strings.ToLower(name), queryLower) ||
			strings.Contains(strings.ToLower(obj.MapName), queryLower)
		if matchByID || matchByGUID || matchByNameOrMap {
			hits = append(hits, obj)
		}
	}

	if len(hits) == 0 {
		fmt.Println("Контейнеры не найдены.")
		return
	}

	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if a.MapName != b.MapName {
			return a.MapName < b.MapName
		}
		if a.LocationX/64 != b.LocationX/64 {
			return a.LocationX/64 < b.LocationX/64
		}
		if a.LocationY/64 != b.LocationY/64 {
			return a.LocationY/64 < b.LocationY/64
		}
		nameA, nameB := containerObjectName(idx, *a), containerObjectName(idx, *b)
		if nameA != nameB {
			return nameA < nameB
		}
		if a.GUID != b.GUID {
			return a.GUID < b.GUID
		}
		if a.PrototypeID != b.PrototypeID {
			return a.PrototypeID < b.PrototypeID
		}
		return a.SourcePath < b.SourcePath
	})

	fmt.Printf("Найдено контейнеров: %d\n", len(hits))
	for _, obj := range hits {
		name := containerObjectName(idx, *obj)
		guid := "без GUID"
		if obj.HasGUID && obj.GUID != "" {
			guid = obj.GUID
		}
		fmt.Printf("\n=== %s (Proto #%d, GUID: %s) ===\n", name, obj.PrototypeID, guid)
		fmt.Printf("  Карта: %s, сектор: (%d, %d), тайл: (%d, %d)\n",
			obj.MapName, obj.LocationX/64, obj.LocationY/64, obj.LocationX, obj.LocationY)
		fmt.Printf("  Файл-источник: %s%s\n", obj.SourcePath, dSrc(vfs, obj.SourcePath))

		if flags, ok := effectiveObjFlags(obj, idx.protosByID); ok {
			fmt.Printf("  obj_flags: %s\n", formatObjFlags(flags))
		} else {
			fmt.Println("  obj_flags: не заданы")
		}

		lockDifficulty, hasLockDifficulty := effectiveObjectLockDifficulty(*obj, idx.protosByID)
		if hasLockDifficulty && lockDifficulty > 0 {
			fmt.Printf("  Сложность взлома: %d\n", lockDifficulty)
		}
		keyID, hasKeyID := effectiveObjectKeyID(*obj, idx.protosByID)
		if hasKeyID && isValidID(keyID) {
			fmt.Printf("  KeyID: #%d", keyID)
			if keyName := idx.keyNames[keyID]; keyName != "" {
				fmt.Printf(" — %s", keyName)
			}
			fmt.Println()
			printContainerKeyLocations(idx, keyID)
		} else {
			fmt.Println("  Ключ: не задан")
		}

		printContainerScripts(vfs, idx, *obj, "Скрипты контейнера (SCRIPTS_IDX)")
		invSrc, hasInvSrc := effectiveObjectInventorySource(*obj, idx.protosByID)
		if hasInvSrc && invSrc != 0 {
			rule := idx.invenSources[invSrc]
			if rule == "" {
				rule = "<описание InvenSource не найдено>"
			}
			fmt.Printf("\n  Генератор лута (InvenSource #%d): %s\n", invSrc, rule)
		}
		printContainerInventory(vfs, idx, *obj)
	}
}
