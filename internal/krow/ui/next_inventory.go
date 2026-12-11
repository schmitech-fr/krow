package ui

import (
	"fmt"
	"net/http"

	"github.com/a-h/templ"
)

// Helpers of the modern Inventories screens (next_inventory.templ).

func inventoryEditURL(it InventoryRow) string { return "/inventories/" + it.ID + "/edit" }

// inventoryRowAttrs makes a row open the form on click — but only for somebody who can use it: an
// inventory has no read-only page, so a reader's row stays inert rather than leading to a refusal.
func inventoryRowAttrs(nav Nav, it InventoryRow) templ.Attributes {
	if !nav.Can("author") {
		return templ.Attributes{}
	}
	return rowAttrs(inventoryEditURL(it))
}

// inventoryActions is a row's menu. Delete is offered only while nothing runs against the inventory;
// the handler refuses either way, and hiding it spares a refusal whose reason is in the Used by column.
func inventoryActions(nav Nav, it InventoryRow) []rowAction {
	if !nav.Can("author") {
		return nil
	}
	out := []rowAction{{Label: "Edit", Icon: "pencil", Href: inventoryEditURL(it)}}
	if len(it.UsedBy) == 0 && !it.UsedByErr {
		out = append(out, rowAction{Label: "Delete", Icon: "trash", Danger: true, Divider: true, Post: true,
			Href: "/inventories/" + it.ID + "/delete"})
	}
	return out
}

func inventoryUsedText(it InventoryRow) string {
	switch {
	case it.UsedByErr:
		return "could not check"
	case len(it.UsedBy) == 0:
		return "—"
	}
	return usedByLabel(it)
}

func inventoryUsedTitle(it InventoryRow) string {
	if it.UsedByErr || len(it.UsedBy) == 0 {
		return inventoryUsedText(it)
	}
	return fmt.Sprintf("%d: %s", len(it.UsedBy), joinNames(it.UsedBy))
}

func joinNames(xs []string) string {
	out := ""
	for i, x := range xs {
		if i > 0 {
			out += ", "
		}
		out += x
	}
	return out
}

// Input classes, written out in full for the Tailwind scanner.
func invInputClass(bad bool) string {
	const base = "h-9 w-full rounded-lg border bg-surface px-3 text-[13.5px] leading-normal text-ink placeholder:text-ink-3 focus-visible:outline-2 focus-visible:outline-offset-0 focus-visible:outline-accent "
	if bad {
		return base + "border-fail"
	}
	return base + "border-line"
}

func invAreaClass(bad bool) string {
	const base = "w-full rounded-lg border bg-surface px-3 py-2 font-mono text-[12.5px] leading-5 text-ink focus-visible:outline-2 focus-visible:outline-offset-0 focus-visible:outline-accent "
	if bad {
		return base + "border-fail"
	}
	return base + "border-line"
}

// inventoryScanComponent picks the host-keys fragment in the skin of the request: it is an htmx swap
// target, so the markup that comes back has to match the page it lands in.
func inventoryScanComponent(r *http.Request, v InventoryScanView) templ.Component {
	return NextInventoryScan(v)
}
