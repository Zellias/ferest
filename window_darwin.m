#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>
#include "_cgo_export.h"

@interface FerestApp : NSObject <NSApplicationDelegate, WKUIDelegate>
@property NSWindow *window;
@end

@implementation FerestApp
// Closing the window keeps the app running so it can still be found; Cmd+Q quits.
- (BOOL)applicationShouldTerminateAfterLastWindowClosed:(NSApplication *)app { return NO; }

- (BOOL)applicationShouldHandleReopen:(NSApplication *)app hasVisibleWindows:(BOOL)visible {
	[self.window makeKeyAndOrderFront:nil];
	return YES;
}

// Files dropped on the icon or sent with "Open With".
- (void)application:(NSApplication *)app openURLs:(NSArray<NSURL *> *)urls {
	for (NSURL *u in urls) if (u.isFileURL) ferestOpenFile((char *)u.path.UTF8String);
	[self.window makeKeyAndOrderFront:nil];
}

// The "send with Ferest" entry in Finder's right-click menu.
- (void)sendFiles:(NSPasteboard *)pasteboard userData:(NSString *)data error:(NSString **)error {
	NSArray<NSURL *> *urls = [pasteboard readObjectsForClasses:@[[NSURL class]]
		options:@{NSPasteboardURLReadingFileURLsOnlyKey: @YES}];
	[self application:NSApp openURLs:urls];
	[NSApp activateIgnoringOtherApps:YES];
}

// Without this, "choose file" buttons in the page do nothing.
- (void)webView:(WKWebView *)view runOpenPanelWithParameters:(WKOpenPanelParameters *)params
	initiatedByFrame:(WKFrameInfo *)frame completionHandler:(void (^)(NSArray<NSURL *> *))done {
	NSOpenPanel *panel = [NSOpenPanel openPanel];
	BOOL folders = NO;
	if (@available(macOS 10.13.4, *)) folders = params.allowsDirectories;
	panel.canChooseDirectories = folders;
	panel.canChooseFiles = !folders;
	panel.allowsMultipleSelection = params.allowsMultipleSelection;
	[panel beginSheetModalForWindow:self.window completionHandler:^(NSModalResponse r) {
		done(r == NSModalResponseOK ? panel.URLs : nil);
	}];
}
@end

static FerestApp *ferest;

static NSMenuItem *submenu(NSMenu *bar, NSString *title) {
	NSMenuItem *item = [bar addItemWithTitle:title action:nil keyEquivalent:@""];
	item.submenu = [[NSMenu alloc] initWithTitle:title];
	return item;
}

void ferestRun(const char *url) {
	@autoreleasepool {
		NSApplication *app = [NSApplication sharedApplication];
		[app setActivationPolicy:NSApplicationActivationPolicyRegular];
		ferest = [FerestApp new];
		app.delegate = ferest;
		app.servicesProvider = ferest;

		NSMenu *bar = [NSMenu new];
		NSMenu *main = submenu(bar, @"Ferest").submenu;
		[main addItemWithTitle:@"Hide Ferest" action:@selector(hide:) keyEquivalent:@"h"];
		[main addItemWithTitle:@"Quit Ferest" action:@selector(terminate:) keyEquivalent:@"q"];
		NSMenu *edit = submenu(bar, @"Edit").submenu;
		[edit addItemWithTitle:@"Cut" action:@selector(cut:) keyEquivalent:@"x"];
		[edit addItemWithTitle:@"Copy" action:@selector(copy:) keyEquivalent:@"c"];
		[edit addItemWithTitle:@"Paste" action:@selector(paste:) keyEquivalent:@"v"];
		[edit addItemWithTitle:@"Select All" action:@selector(selectAll:) keyEquivalent:@"a"];
		NSMenu *win = submenu(bar, @"Window").submenu;
		[win addItemWithTitle:@"Close" action:@selector(performClose:) keyEquivalent:@"w"];
		[win addItemWithTitle:@"Minimize" action:@selector(performMiniaturize:) keyEquivalent:@"m"];
		app.mainMenu = bar;

		NSWindow *w = [[NSWindow alloc] initWithContentRect:NSMakeRect(0, 0, 720, 780)
			styleMask:NSWindowStyleMaskTitled | NSWindowStyleMaskClosable |
				NSWindowStyleMaskMiniaturizable | NSWindowStyleMaskResizable
			backing:NSBackingStoreBuffered defer:NO];
		w.title = @"فرست";
		w.releasedWhenClosed = NO;
		w.minSize = NSMakeSize(420, 500);
		[w center];
		WKWebView *web = [[WKWebView alloc] initWithFrame:w.contentView.bounds];
		web.UIDelegate = ferest;
		web.autoresizingMask = NSViewWidthSizable | NSViewHeightSizable;
		[w.contentView addSubview:web];
		[web loadRequest:[NSURLRequest requestWithURL:[NSURL URLWithString:@(url)]]];
		ferest.window = w;

		[w makeKeyAndOrderFront:nil];
		[app activateIgnoringOtherApps:YES];
		[app run];
	}
}

// Brings the window forward when another computer asks to connect.
void ferestAttention(void) {
	dispatch_async(dispatch_get_main_queue(), ^{
		[ferest.window makeKeyAndOrderFront:nil];
		[NSApp requestUserAttention:NSCriticalRequest];
	});
}

// Shows the system folder chooser; returns NULL if cancelled. Must not be called on the main thread.
char *ferestChooseFolder(void) {
	__block char *picked = NULL;
	dispatch_sync(dispatch_get_main_queue(), ^{
		NSOpenPanel *panel = [NSOpenPanel openPanel];
		panel.canChooseDirectories = YES;
		panel.canChooseFiles = NO;
		panel.canCreateDirectories = YES;
		[NSApp activateIgnoringOtherApps:YES];
		if ([panel runModal] == NSModalResponseOK) picked = strdup(panel.URL.path.UTF8String);
	});
	return picked;
}
