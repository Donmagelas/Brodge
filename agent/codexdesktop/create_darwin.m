//go:build darwin && cgo

#import <AppKit/AppKit.h>
#import <ApplicationServices/ApplicationServices.h>
#import <Carbon/Carbon.h>
#include <stdint.h>
#include <unistd.h>

// The adapter targets AX elements in the installed Desktop, never coordinates
// or an arbitrary foreground input. All error strings are fixed diagnostics.
typedef struct {
    AXUIElementRef app, window, input;
    pid_t pid;
    char *prompt;
    bool submitted;
} BrodgeDraft;

// Health checks never request permission or inspect another application's UI.
int brodgeAccessibilityGranted(void) { return AXIsProcessTrusted() ? 1 : 0; }
// Shows the system prompt once; the user retries creation after granting.
void brodgeRequestAccessibility(void) {
    NSDictionary *options=@{(id)kAXTrustedCheckOptionPrompt:@YES};
    AXIsProcessTrustedWithOptions((CFDictionaryRef)options);
}

// Each cgo call gets a bounded AX traversal, including nested menu searches.
// A hung Desktop cannot hold the worker indefinitely during prepare or send.
static __thread NSTimeInterval deadline;
static bool withinDeadline(void) { return [NSProcessInfo processInfo].systemUptime < deadline; }

static id attr(AXUIElementRef el, CFStringRef key) {
    CFTypeRef value = NULL;
    if (!el || !withinDeadline() || AXUIElementCopyAttributeValue(el, key, &value) != kAXErrorSuccess) return nil;
    return [(id)value autorelease];
}
static NSString *stringAttr(AXUIElementRef el, CFStringRef key) {
    id v = attr(el, key);
    return [v isKindOfClass:[NSString class]] ? v : @"";
}
static void collect(AXUIElementRef root, NSString *role, NSMutableArray *out, int depth, int *budget) {
    if (!root || !withinDeadline() || depth > 60 || --*budget < 0) return;
    if ([stringAttr(root, kAXRoleAttribute) isEqualToString:role]) [out addObject:(id)root];
    id children = attr(root, kAXChildrenAttribute);
    if ([children isKindOfClass:[NSArray class]]) for (id child in children) collect((AXUIElementRef)child, role, out, depth+1, budget);
}
// The composer normalizes whitespace, so compare words only.
static NSString *words(NSString *text) {
    NSArray *parts=[text componentsSeparatedByCharactersInSet:[NSCharacterSet whitespaceAndNewlineCharacterSet]];
    return [[parts filteredArrayUsingPredicate:[NSPredicate predicateWithFormat:@"length > 0"]] componentsJoinedByString:@" "];
}
static bool textEquals(AXUIElementRef input, NSString *expected) {
    id value=attr(input,kAXValueAttribute);
    // A missing/unreadable value is not evidence of any draft.
    return [value isKindOfClass:[NSString class]] && [words(value) isEqualToString:words(expected)];
}
// Desktop's ProseMirror composer is an AXTextArea. A window can show more
// than one (for example a side chat), so pick the only one holding the text.
// The AX tree can reference one field several times; count it once.
static AXUIElementRef composerWithText(AXUIElementRef window, NSString *text, NSString **diagnostic) {
    NSMutableArray *found=[NSMutableArray array]; int budget=12000;
    collect(window,@"AXTextArea",found,0,&budget);
    NSMutableArray *matches=[NSMutableArray array];
    for(id input in found) {
        if(!textEquals((AXUIElementRef)input,text)) continue;
        bool seen=false;
        for(id match in matches) if(CFEqual((CFTypeRef)match,(CFTypeRef)input)) seen=true;
        if(!seen) [matches addObject:input];
    }
    if(diagnostic) *diagnostic=[NSString stringWithFormat:@"desktop-composer-lookup(inputs=%lu,matches=%lu,visited=%d,timeout=%d)",(unsigned long)found.count,(unsigned long)matches.count,12000-budget,!withinDeadline()];
    if(!withinDeadline() || budget<0 || matches.count!=1) return NULL;
    return (AXUIElementRef)CFRetain((CFTypeRef)matches[0]);
}
static bool emptyComposer(AXUIElementRef input) {
    if(textEquals(input,@"")) return true;
    // CSS placeholder text is exposed as AXValue; Send remains AX-enabled even
    // for an empty editor. Paste appends without clearing a draft, and its
    // complete resulting text must match before any send can happen.
    for(NSString *label in @[@"Do anything",@"随心输入",@"想做什麼都可以",@"Work with Codex",@"和 Codex 一起工作",@"Ask Codex to do anything"])
        if(textEquals(input,label)) return true;
    return false;
}
// Explicit, read-only inspection. Use the same traversal as composer() so that
// repeated AX references remain visible in matches, with separate node IDs.
// Never return values, titles, document URLs, or other user-provided text.
static id diagnosticBool(AXUIElementRef element, CFStringRef key) {
    id value=attr(element,key);
    return [value isKindOfClass:[NSNumber class]] ? @([value boolValue]) : [NSNull null];
}
static id diagnosticFrame(AXUIElementRef element) {
    id position=attr(element,kAXPositionAttribute), size=attr(element,kAXSizeAttribute);
    CGPoint p; CGSize s;
    if(!position || !size || CFGetTypeID((CFTypeRef)position)!=AXValueGetTypeID() ||
       CFGetTypeID((CFTypeRef)size)!=AXValueGetTypeID() ||
       !AXValueGetValue((AXValueRef)position,kAXValueCGPointType,&p) ||
       !AXValueGetValue((AXValueRef)size,kAXValueCGSizeType,&s)) return [NSNull null];
    return @{@"x":@(p.x),@"y":@(p.y),@"width":@(s.width),@"height":@(s.height)};
}
static NSUInteger diagnosticID(id element, NSMutableArray *nodes) {
    for(NSUInteger i=0;i<nodes.count;i++) if(CFEqual((CFTypeRef)element,(CFTypeRef)nodes[i])) return i+1;
    [nodes addObject:element]; return nodes.count;
}
static NSDictionary *composerInspection(AXUIElementRef window) {
    NSMutableArray *found=[NSMutableArray array]; int budget=12000;
    collect(window,@"AXTextArea",found,0,&budget);
    bool traversalBudgetOK=withinDeadline() && budget>=0;
    NSMutableArray *nodes=[NSMutableArray array], *parents=[NSMutableArray array], *matches=[NSMutableArray array];
    // Bound response size even when an AX tree is malformed or cyclic.
    for(NSUInteger i=0;i<MIN(found.count,64);i++) {
        AXUIElementRef input=(AXUIElementRef)found[i];
        id value=attr(input,kAXValueAttribute);
        NSString *kind=@"unreadable";
        if([value isKindOfClass:[NSString class]]) kind=emptyComposer(input)?@"empty-or-placeholder":@"nonempty";
        Boolean settable=false;
        id valueSettable=[NSNull null];
        if(withinDeadline() && AXUIElementIsAttributeSettable(input,kAXValueAttribute,&settable)==kAXErrorSuccess) valueSettable=@(settable);
        NSMutableArray *ancestors=[NSMutableArray array];
        id parent=attr(input,kAXParentAttribute);
        for(int depth=0;parent && depth<12 && withinDeadline();depth++) {
            NSString *role=stringAttr((AXUIElementRef)parent,kAXRoleAttribute);
            // Only fixed role names, even if an app supplies arbitrary text.
            if(![@[@"AXWindow",@"AXWebArea",@"AXGroup",@"AXScrollArea",@"AXSplitGroup",@"AXTabGroup",@"AXSheet",@"AXDialog",@"AXToolbar",@"AXList",@"AXRow",@"AXUnknown"] containsObject:role]) role=@"unknown";
            [ancestors addObject:@{@"node":@(diagnosticID(parent,parents)),@"role":role,@"frame":diagnosticFrame((AXUIElementRef)parent)}];
            if(CFEqual((CFTypeRef)parent,window)) break;
            id next=attr((AXUIElementRef)parent,kAXParentAttribute);
            if(next && CFEqual((CFTypeRef)next,(CFTypeRef)parent)) break;
            parent=next;
        }
        [matches addObject:@{@"match":@(i+1),@"node":@(diagnosticID((id)input,nodes)),
            @"frame":diagnosticFrame(input),@"focused":diagnosticBool(input,kAXFocusedAttribute),
            @"enabled":diagnosticBool(input,kAXEnabledAttribute),@"hidden":diagnosticBool(input,CFSTR("AXHidden")),
            @"value_settable":valueSettable,@"value_kind":kind,
            @"value_length":[value isKindOfClass:[NSString class]]?@([value length]):(id)[NSNull null],
            @"ancestors":ancestors}];
    }
    id frame=diagnosticFrame(window);
    return @{@"inputs":@(found.count),@"reported_unique_nodes":@(nodes.count),@"visited":@(12000-budget),
        @"traversal_budget_ok":@(traversalBudgetOK),@"details_budget_ok":@(withinDeadline() && found.count<=64),
        @"traversal_depth_limit":@60,@"ancestor_limit":@12,@"reported_match_limit":@64,
        @"window_frame":frame,@"matches":matches};
}
char *brodgeInspectComposer(char **error) {
    @autoreleasepool {
        deadline=[NSProcessInfo processInfo].systemUptime+20;
        // No prompt, activation, shortcut, focus change, paste, or submission.
        if(!AXIsProcessTrusted()) { *error=strdup("Brodge 尚无辅助功能权限；此次检查不会请求授权"); return NULL; }
        NSArray *apps=[NSRunningApplication runningApplicationsWithBundleIdentifier:@"com.openai.codex"];
        if(apps.count!=1) { *error=strdup("请先打开一个 Codex Desktop 实例"); return NULL; }
        AXUIElementRef app=AXUIElementCreateApplication([apps[0] processIdentifier]);
        AXUIElementSetMessagingTimeout(app,2);
        id window=attr(app,kAXFocusedWindowAttribute);
        if(!window) { CFRelease(app); *error=strdup("desktop-focused-window-missing"); return NULL; }
        NSMutableDictionary *report=[[composerInspection((AXUIElementRef)window) mutableCopy] autorelease];
        id after=attr(app,kAXFocusedWindowAttribute);
        report[@"same_window_after"]=@(after && CFEqual((CFTypeRef)after,(CFTypeRef)window));
        report[@"captured_at"]=[[NSDate date] description];
        NSData *data=[NSJSONSerialization dataWithJSONObject:report options:0 error:nil];
        CFRelease(app);
        if(!data) { *error=strdup("desktop-composer-report-unavailable"); return NULL; }
        return strdup([[[NSString alloc] initWithData:data encoding:NSUTF8StringEncoding] autorelease].UTF8String);
    }
}
static bool sameWindow(BrodgeDraft *d) {
    id window = attr(d->app, kAXFocusedWindowAttribute);
    return window && CFEqual((CFTypeRef)window, d->window);
}
static bool keyPair(pid_t pid, CGKeyCode key, CGEventFlags flags) {
    CGEventRef down=CGEventCreateKeyboardEvent(NULL,key,true), up=CGEventCreateKeyboardEvent(NULL,key,false);
    if (!down || !up) { if(down) CFRelease(down); if(up) CFRelease(up); return false; }
    CGEventSetFlags(down,flags);
    CGEventSetFlags(up,flags);
    CGEventPostToPid(pid,down); CGEventPostToPid(pid,up);
    CFRelease(down); CFRelease(up); return true;
}

void brodgeCloseDraft(uintptr_t handle) {
    BrodgeDraft *d=(BrodgeDraft *)handle; if(!d) return;
    if(d->app) CFRelease(d->app); if(d->window) CFRelease(d->window);
    if(d->input) CFRelease(d->input);
    free(d->prompt); free(d);
}
// The caller has opened codex://new?prompt=…; wait for Desktop to show that
// draft. Nothing here types, pastes or sends.
uintptr_t brodgePrepareDraft(const char *prompt, char **error) {
    @autoreleasepool {
        deadline=[NSProcessInfo processInfo].systemUptime+20;
        NSArray *apps=[NSRunningApplication runningApplicationsWithBundleIdentifier:@"com.openai.codex"];
        if(apps.count!=1) { *error=strdup("请先打开 Codex Desktop，再重试创建"); return 0; }
        BrodgeDraft *d=calloc(1,sizeof(BrodgeDraft)); d->pid=[apps[0] processIdentifier]; d->prompt=strdup(prompt);
        d->app=AXUIElementCreateApplication(d->pid); AXUIElementSetMessagingTimeout(d->app,2);
        // Electron builds its web content tree only for clients that ask for it.
        AXUIElementSetAttributeValue(d->app,CFSTR("AXManualAccessibility"),kCFBooleanTrue);
        NSString *text=[NSString stringWithUTF8String:prompt];
        NSString *diagnostic=@"desktop-focused-window-missing";
        for(int i=0;withinDeadline() && i<100 && !d->input;i++) {
            usleep(100000);
            id window=attr(d->app,kAXFocusedWindowAttribute); if(!window) continue;
            AXUIElementRef input=composerWithText((AXUIElementRef)window,text,&diagnostic);
            if(!input) continue;
            d->input=input; d->window=(AXUIElementRef)CFRetain((CFTypeRef)window);
        }
        if(!d->input) { *error=strdup(diagnostic.UTF8String); brodgeCloseDraft((uintptr_t)d); return 0; }
        return (uintptr_t)d;
    }
}
// Returns 0 when Desktop took the draft, 1 when the key was never posted, and
// 2 when the outcome is unknown. The key is posted at most once.
int brodgeSubmitDraft(uintptr_t handle, char **error) {
    @autoreleasepool {
        deadline=[NSProcessInfo processInfo].systemUptime+40;
        BrodgeDraft *d=(BrodgeDraft *)handle;
        NSString *text=d ? [NSString stringWithUTF8String:d->prompt] : nil;
        if(!d || d->submitted || !sameWindow(d)) { *error=strdup("desktop-window-changed-before-send"); return 1; }
        AXUIElementRef input=composerWithText(d->window,text,NULL);
        bool stillInput=input && CFEqual(input,d->input); if(input) CFRelease(input);
        if(!stillInput) { *error=strdup("desktop-draft-changed-before-send"); return 1; }
        // AXPress on Send reports success without submitting. Use the composer's
        // own Cmd+Enter command on the focused draft; the Go side rejects remaps.
        if(AXUIElementSetAttributeValue(d->input,kAXFocusedAttribute,kCFBooleanTrue)!=kAXErrorSuccess) { *error=strdup("desktop-send-focus-unavailable"); return 1; }
        id focused=attr(d->app,kAXFocusedUIElementAttribute);
        if(!focused || !CFEqual((CFTypeRef)focused,d->input) || !textEquals(d->input,text)) { *error=strdup("desktop-send-focus-changed"); return 1; }
        d->submitted=true;
        if(!withinDeadline() || !keyPair(d->pid,kVK_Return,kCGEventFlagMaskCommand)) { *error=strdup("desktop-send-key-failed"); return 1; }
        // Desktop clears or replaces the composer once it takes the message.
        // Starting a conversation can be slow, so a draft still shown is not
        // proof either way. An unreadable composer is not proof either; the
        // conversation history decides, so stop waiting.
        for(int i=0;withinDeadline() && i<150;i++) {
            usleep(200000);
            id value=attr(d->input,kAXValueAttribute);
            if(![value isKindOfClass:[NSString class]]) { *error=strdup("desktop-composer-unreadable-after-send"); return 2; }
            if(![words(value) isEqualToString:words(text)]) return 0;
        }
        *error=strdup("desktop-draft-still-shown-after-send"); return 2;
    }
}
