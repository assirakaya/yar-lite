package main

/*
#cgo pkg-config: ayatana-appindicator3-0.1 gtk+-3.0
#include <stdlib.h>
#include <gtk/gtk.h>
#include <libayatana-appindicator/app-indicator.h>

extern void goOnMenuAction(int actionID);
extern void goOnRebuildMenu(void);

static AppIndicator *g_indicator = NULL;

static void on_menu_activate(GtkMenuItem *item, gpointer user_data) {
	(void)item;
	int id = GPOINTER_TO_INT(user_data);
	goOnMenuAction(id);
}

static gboolean idle_rebuild_cb(gpointer data) {
	(void)data;
	goOnRebuildMenu();
	return G_SOURCE_REMOVE;
}

static gboolean idle_quit_cb(gpointer data) {
	(void)data;
	gtk_main_quit();
	return G_SOURCE_REMOVE;
}

static int tray_init(const char *icon_dir, const char *icon_name) {
	if (!gtk_init_check(NULL, NULL)) {
		return 0;
	}
	g_indicator = app_indicator_new_with_path(
		"yar-tray",
		icon_name,
		APP_INDICATOR_CATEGORY_APPLICATION_STATUS,
		(icon_dir && icon_dir[0] != '\0') ? icon_dir : NULL
	);
	if (!g_indicator) {
		return 0;
	}
	app_indicator_set_icon_full(g_indicator, icon_name, "yar-tray");
	app_indicator_set_title(g_indicator, "yar-tray (Radiko)");
	app_indicator_set_status(g_indicator, APP_INDICATOR_STATUS_ACTIVE);
	return 1;
}

static void tray_set_icon(const char *icon_name, const char *desc) {
	if (!g_indicator) return;
	app_indicator_set_icon_full(g_indicator, icon_name, desc ? desc : "yar-tray");
}

static GtkWidget* tray_menu_new(void) {
	return gtk_menu_new();
}

static void tray_menu_add_item(GtkWidget *menu, const char *label, int action_id, int enabled) {
	GtkWidget *item = gtk_menu_item_new_with_label(label);
	gtk_widget_set_sensitive(item, enabled ? TRUE : FALSE);
	if (enabled && action_id >= 0) {
		g_signal_connect(item, "activate", G_CALLBACK(on_menu_activate), GINT_TO_POINTER(action_id));
	}
	gtk_menu_shell_append(GTK_MENU_SHELL(menu), item);
}

static void tray_menu_add_separator(GtkWidget *menu) {
	GtkWidget *sep = gtk_separator_menu_item_new();
	gtk_menu_shell_append(GTK_MENU_SHELL(menu), sep);
}

static GtkWidget* tray_menu_add_submenu(GtkWidget *parent_menu, const char *label, int enabled) {
	GtkWidget *item = gtk_menu_item_new_with_label(label);
	gtk_widget_set_sensitive(item, enabled ? TRUE : FALSE);
	GtkWidget *sub = gtk_menu_new();
	gtk_menu_item_set_submenu(GTK_MENU_ITEM(item), sub);
	gtk_menu_shell_append(GTK_MENU_SHELL(parent_menu), item);
	return sub;
}

static void tray_apply_menu(GtkWidget *menu) {
	if (!g_indicator) return;
	gtk_widget_show_all(menu);
	app_indicator_set_menu(g_indicator, GTK_MENU(menu));
}

static void tray_schedule_rebuild(void) {
	g_idle_add(idle_rebuild_cb, NULL);
}

static void tray_schedule_quit(void) {
	g_idle_add(idle_quit_cb, NULL);
}

static void tray_run_loop(void) {
	gtk_main();
}
*/
import "C"

import (
	"sync"
	"unsafe"
)

type trayMenu struct {
	w *C.GtkWidget
}

var (
	trayActionMu sync.Mutex
	trayActions  []func()
	trayRebuild  func()
)

//export goOnMenuAction
func goOnMenuAction(actionID C.int) {
	id := int(actionID)
	trayActionMu.Lock()
	var fn func()
	if id >= 0 && id < len(trayActions) {
		fn = trayActions[id]
	}
	trayActionMu.Unlock()

	if fn != nil {
		// Execute action off the GTK main loop so network/mpv calls never freeze the tray.
		go fn()
	}
}

//export goOnRebuildMenu
func goOnRebuildMenu() {
	if trayRebuild != nil {
		trayRebuild()
	}
}

func resetTrayActions() {
	trayActionMu.Lock()
	trayActions = trayActions[:0]
	trayActionMu.Unlock()
}

func registerTrayAction(fn func()) int {
	trayActionMu.Lock()
	id := len(trayActions)
	trayActions = append(trayActions, fn)
	trayActionMu.Unlock()
	return id
}

func trayInit(iconDir, iconName string) bool {
	cDir := C.CString(iconDir)
	cIcon := C.CString(iconName)
	defer C.free(unsafe.Pointer(cDir))
	defer C.free(unsafe.Pointer(cIcon))
	return C.tray_init(cDir, cIcon) != 0
}

func traySetIcon(iconName, desc string) {
	cIcon := C.CString(iconName)
	cDesc := C.CString(desc)
	defer C.free(unsafe.Pointer(cIcon))
	defer C.free(unsafe.Pointer(cDesc))
	C.tray_set_icon(cIcon, cDesc)
}

func newTrayMenu() trayMenu {
	return trayMenu{w: C.tray_menu_new()}
}

func (m trayMenu) addLabel(label string) {
	cLabel := C.CString(label)
	defer C.free(unsafe.Pointer(cLabel))
	C.tray_menu_add_item(m.w, cLabel, -1, 0)
}

func (m trayMenu) addAction(label string, fn func()) {
	id := registerTrayAction(fn)
	cLabel := C.CString(label)
	defer C.free(unsafe.Pointer(cLabel))
	C.tray_menu_add_item(m.w, cLabel, C.int(id), 1)
}

func (m trayMenu) addSeparator() {
	C.tray_menu_add_separator(m.w)
}

func (m trayMenu) addSubmenu(label string, enabled bool) trayMenu {
	cLabel := C.CString(label)
	defer C.free(unsafe.Pointer(cLabel))
	en := C.int(0)
	if enabled {
		en = 1
	}
	return trayMenu{w: C.tray_menu_add_submenu(m.w, cLabel, en)}
}

func (m trayMenu) apply() {
	C.tray_apply_menu(m.w)
}

func trayScheduleRebuild() {
	C.tray_schedule_rebuild()
}

func trayScheduleQuit() {
	C.tray_schedule_quit()
}

func trayRunLoop() {
	C.tray_run_loop()
}
