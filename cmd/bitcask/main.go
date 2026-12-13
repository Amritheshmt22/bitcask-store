// Command bitcask is a tiny CLI over the store.
//
//	bitcask -dir ./data put name amrithesh
//	bitcask -dir ./data get name
//	bitcask -dir ./data list
//	bitcask -dir ./data del name
//	bitcask -dir ./data stats
//	bitcask -dir ./data compact
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"bitcask/store"
)

func main() {
	dir := flag.String("dir", "./data", "directory holding the data file")
	flag.Parse()

	args := flag.Args()
	if len(args) == 0 {
		usage()
		os.Exit(2)
	}

	db, err := store.Open(*dir)
	if err != nil {
		fail(err)
	}
	defer func() { _ = db.Close() }()

	switch args[0] {
	case "put":
		if len(args) != 3 {
			usage()
			os.Exit(2)
		}
		if err := db.Put(args[1], args[2]); err != nil {
			fail(err)
		}
		fmt.Printf("stored %q\n", args[1])

	case "get":
		if len(args) != 2 {
			usage()
			os.Exit(2)
		}
		value, ok, err := db.Get(args[1])
		if err != nil {
			fail(err)
		}
		if !ok {
			fmt.Fprintf(os.Stderr, "key %q not found\n", args[1])
			os.Exit(1)
		}
		fmt.Println(value)

	case "del":
		if len(args) != 2 {
			usage()
			os.Exit(2)
		}
		if err := db.Delete(args[1]); err != nil {
			fail(err)
		}
		fmt.Printf("deleted %q\n", args[1])

	case "list":
		for _, key := range db.Keys() {
			value, _, err := db.Get(key)
			if err != nil {
				fail(err)
			}
			fmt.Printf("%s = %s\n", key, value)
		}

	case "stats":
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(db.Stats())

	case "compact":
		before := db.Stats()
		if err := db.Compact(); err != nil {
			fail(err)
		}
		after := db.Stats()
		fmt.Printf("compacted: %d bytes -> %d bytes (%.1f%% reclaimed), %d keys intact\n",
			before.FileBytes, after.FileBytes, before.Waste*100, after.Keys)

	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: bitcask [-dir DIR] <put|get|del|list|stats|compact> [key] [value]")
}

func fail(err error) {
	fmt.Fprintf(os.Stderr, "bitcask: %v\n", err)
	os.Exit(1)
}
