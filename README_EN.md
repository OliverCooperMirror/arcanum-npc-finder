# arcanum-npc-finder

A Go command-line (CLI) utility for deep static analysis, indexing, and searching of game entities in **Arcanum: Of Steamworks and Magick Obscura**.

The tool directly parses the engine's binary formats (`.dat` archives, version `119` objects, `.sec` sectors, `.scr` script bytecode, `.dlg` dialogs, and `.mes` tables) with zero external dependencies, builds a relationship graph between characters, scripts, dialogs, items, and quests, and accounts for resource layering and runtime patches from the **UAP (Unofficial Arcanum Patch)**.

---

## Features

* **Virtual File System (VFS) with UAP Support**:
  * Reads `DAT ` and `DAT1` archive formats with `zlib` decompression and file descriptor caching.
  * Preserves the exact resource override order of the vanilla game and patches: `tig.dat` → unpacked folders → `arcanum*.dat` → `data/` → UAP global archives and hotfixes (`modern-ui`) → module files, numbered `.patchN` archives, and unpacked module directories.
  * Applies runtime patches from `rules/map.patch` (overriding names, scripts, and `obj_flags` bitmasks) prior to searching.
  * Displays the exact source archive or file for every resolved asset (`[источник: ...]`).
* **Deduplication & Inheritance**:
  * Merges instance scripts and flags (`.mob`/`.sec`) with their base prototypes (`.pro`).
  * Deduplicates objects by `GUID` following strict source priority: standalone `.mob` > map mobile bundle (ROT13 + reversed) > static `.sec`.
* **Script Call Graph & Transitive Analysis**:
  * Performs forward and reverse traversal of `.scr` call graphs (`SAT_CALL_SCRIPT`, `SAT_CHANGE_SCRIPT`, etc.).
  * Identifies external triggers driving NPC behavior as well as transitively invoked dialogs.
* **Procedural Sector Support**:
  * Reconstructs sectors that lack dedicated `.sec` files using the `terrain.tdf` biome map and templates from `terrain/`.

---

## Requirements & Build

* **Go 1.24.4+** (uses the Go standard library only; no external dependencies).

```bash
go build -o arcanum_npc_finder .
```

---

## Usage & Flags

```bash
./arcanum_npc_finder -game <path_to_game> [flags]
```

### General Options

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-game` | `.` | Path to the root Arcanum directory |
| `-module` | `Arcanum` | Game module name (e.g., `Arcanum` or `Vormantown`) |

### Search Modes

| Flag | Description |
| :--- | :--- |
| `-name <query>` | Search NPCs by name (case-insensitive), including dynamic names assigned in `.dlg` via `kn`/`known_name`. Lists all NPCs when omitted |
| `-guid <query>` | Filter NPCs by `GUID` (exact match or case-insensitive substring) |
| `-details` | Extended inspection for matched NPCs: `obj_flags`, direct and transitive scripts, call chains, dialog lines, `InvenSource`, and grouped inventory |
| `-item <query>` | Search items by name or `ProtoID`: map locations, owners (NPCs/containers), `InvenSource` loot tables, and `InvenSourceBuy` merchants |
| `-key <query>` | Search keys, doors, and locks by description from `gamekey.mes` or numeric `KeyID` |
| `-container <query>` | Search containers (chests, cabinets, stashes) by name, `ProtoID`, `GUID`, map name, or sector (`map_name:X,Y` / `map_name:SectorID`): lock difficulty, required key and its world locations, attached scripts/traps, `InvenSource`, and grouped inventory |
| `-quest <query>` | Search quests by description from `gamequestlog.mes` or `QuestID`, references in `.scr`/`.dlg`, and linked NPCs |
| `-dialog <query>` | Search dialogs by `DialogID`, `.dlg` filename, or dialogue text substring, showing linked NPCs and caller scripts |
| `-sector <query>` | Inspect a map sector (`map_name:X,Y` or `map_name:SectorID`): sector-wide script, tile scripts, and all objects |
| `-script <ScriptID>` | Full reverse lookup of all object prototypes and instances bound to a given `ScriptID` |
| `-gf <query>` | Search references to a global flag (`gf`) or global variable (`gv`) by ID (formats: `42`, `#42`, `gf42`, `gv 42`): occurrences in `.scr`, `.dlg`, `rules/map.patch`, and bound objects/NPCs |
| `-h`, `--help` | Display grouped help output for all options and usage examples (also shown when invoked without arguments) |

---

## Examples

**1. Search an NPC by name with full script, dialog, and inventory breakdown:**
```bash
./arcanum_npc_finder -game /path/to/Arcanum -name "Doc Roberts" -details
```

**2. Search an item by name or prototype ID:**
```bash
./arcanum_npc_finder -game /path/to/Arcanum -item "Arbalah"
./arcanum_npc_finder -game /path/to/Arcanum -item 15085
```

**3. Search a quest with automatic resolution of quest-givers and dialogue lines:**
```bash
./arcanum_npc_finder -game /path/to/Arcanum -quest "Arbalah"
```

**4. Search dialogue lines and linked characters:**
```bash
./arcanum_npc_finder -game /path/to/Arcanum -dialog "Charles Brehgo"
```

**5. Inspect all scripts and objects in a specific map sector:**
```bash
./arcanum_npc_finder -game /path/to/Arcanum -sector "arcanum1-024-fixed:1451,1302"
```

**6. Find doors and containers by key name or `KeyID`:**
```bash
./arcanum_npc_finder -game /path/to/Arcanum -key "Bates"
```

**7. List all objects bound to a specific script:**
```bash
./arcanum_npc_finder -game /path/to/Arcanum -script 2786
```
**8. Inspect containers, locks, traps, and loot by name, map, or sector:**
```bash
./arcanum_npc_finder -game /path/to/Arcanum -container "Chest"
./arcanum_npc_finder -game /path/to/Arcanum -container "arcanum1-024-fixed:1409,1314"
```
**9. Search global flags and variables (`gf` / `gv`) by ID:**
```bash
./arcanum_npc_finder -game /path/to/Arcanum -gf 42
./arcanum_npc_finder -game /path/to/Arcanum -gf "gf42"
```

---

## Project Structure

* `main.go` — Virtual File System (`VFS`), `.dat` archive parser, binary reader (`binReader`), `CP1252 → UTF-8` decoder, version `119` object parser (`.pro`, `.mob`, `.sec`), procedural sector resolver (`terrain.tdf`), `rules/map.patch` applicator, and CLI entry point.
* `npc_details.go` — content index builder (`contentIndex`), `.scr` bytecode and `.dlg` dialogue parsers, call graph (`bfsForward` / `bfsReverse`), NPC inspection, and `-item`, `-key`, `-container`, `-quest`, `-dialog`, `-gf`, `-sector` modes.
* `go.mod` — Go module definition (`arcanum-npc-finder`).

---
## Acknowledgments

* Special thanks to [@cdomergue](https://github.com/cdomergue) for the idea and for [arcanum-modern](https://github.com/cdomergue/arcanum-modern), which served as an inspiration and valuable reference for Arcanum's resource layout and binary formats.
