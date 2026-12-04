//go:build darwin && cgo

package codexdesktop

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestNativeComposerSelection(t *testing.T) {
	// Compile the actual selector with a dictionary-backed AX boundary. This
	// exercises native lookup without inspecting or operating any real app.
	native, err := filepath.Abs("create_darwin.m")
	if err != nil {
		t.Fatal(err)
	}
	source := fmt.Sprintf(`#import <AppKit/AppKit.h>
#import <ApplicationServices/ApplicationServices.h>
static AXError fixtureAttribute(AXUIElementRef element, CFStringRef key, CFTypeRef *out);
static AXError fixtureSettable(AXUIElementRef element, CFStringRef key, Boolean *out);
static void fixturePost(pid_t pid, CGEventRef event);
static AXError fixtureSet(AXUIElementRef element, CFStringRef key, CFTypeRef value) { return kAXErrorSuccess; }
static int fixtureSleep(useconds_t interval) { return 0; }
#define AXUIElementCopyAttributeValue fixtureAttribute
#define AXUIElementIsAttributeSettable fixtureSettable
#define AXUIElementSetAttributeValue fixtureSet
#define CGEventPostToPid fixturePost
#define usleep(interval) fixtureSleep(interval)
#include %q
#undef AXUIElementCopyAttributeValue
#undef AXUIElementIsAttributeSettable
#undef AXUIElementSetAttributeValue
#undef CGEventPostToPid
#undef usleep
static AXError fixtureAttribute(AXUIElementRef element, CFStringRef key, CFTypeRef *out) {
    id value=[(NSDictionary *)element objectForKey:(id)key];
    if(!value) return kAXErrorAttributeUnsupported;
    *out=CFRetain((CFTypeRef)value); return kAXErrorSuccess;
}
static AXError fixtureSettable(AXUIElementRef element, CFStringRef key, Boolean *out) {
    *out=true; return kAXErrorSuccess;
}
static void check(bool ok, const char *message) {
    if(!ok) { fprintf(stderr,"%%s\n",message); exit(1); }
}
static int posted=0;
// What the composer shows after the submit key; nil makes its value unreadable.
static NSMutableDictionary *sendInput=nil;
static id valueAfterSend=nil;
static void fixturePost(pid_t pid, CGEventRef event) {
    check(pid==42,"key delivered to wrong process");
    check(CGEventGetType(event)==(posted%%2==0?kCGEventKeyDown:kCGEventKeyUp),"key event order changed");
    check(CGEventGetIntegerValueField(event,kCGKeyboardEventKeycode)==kVK_Return,"wrong submit key");
    check(CGEventGetFlags(event)==kCGEventFlagMaskCommand,"submit modifiers changed");
    posted++;
    if(posted%%2==0 && sendInput) {
        if(valueAfterSend) sendInput[@"AXValue"]=valueAfterSend; else [sendInput removeObjectForKey:@"AXValue"];
    }
}
int main(void) {
    @autoreleasepool {
        deadline=[NSProcessInfo processInfo].systemUptime+30;
        check(keyPair(42,kVK_Return,kCGEventFlagMaskCommand),"submit key construction failed");
        check(posted==2,"submission dispatched more than one key pair");
        NSMutableDictionary *input=[@{@"AXRole":@"AXTextArea",@"AXValue":@""} mutableCopy];
        NSDictionary *search=@{@"AXRole":@"AXTextField",@"AXValue":@""};
        NSMutableDictionary *window=[@{@"AXRole":@"AXWindow",@"AXChildren":@[search,input]} mutableCopy];
        NSString *diagnostic=nil;
        check(!composerWithText((AXUIElementRef)window,@"user draft",&diagnostic),"empty composer matched a draft");
        check([diagnostic containsString:@"inputs=1,matches=0"],"lookup diagnostic missing");
        check(emptyComposer((AXUIElementRef)input),"empty composer rejected");
        input[@"AXValue"]=@"随心输入\n";
        check(emptyComposer((AXUIElementRef)input),"decorated empty composer rejected");
        input[@"AXValue"]=@"随心输入user draft\n";
        check(!composerWithText((AXUIElementRef)window,@"user draft",NULL),"text appended to an existing draft was accepted");
        input[@"AXValue"]=@"user draft\n";
        AXUIElementRef found=composerWithText((AXUIElementRef)window,@"user draft",NULL);
        check(found && CFEqual(found,(CFTypeRef)input),"prefilled composer was not found");
        check(!emptyComposer(found),"nonempty draft treated as empty");
        input[@"AXValue"]=@"  user\n\ndraft ";
        check(textEquals(found,@"user draft"),"composer whitespace normalization rejected");
        input[@"AXValue"]=@"user draft extra";
        check(!textEquals(found,@"user draft"),"additional draft content ignored");
        [input removeObjectForKey:@"AXValue"];
        check(!textEquals(found,@""),"missing value treated as a draft");
        input[@"AXValue"]=@0;
        check(!textEquals(found,@""),"nontext value treated as a draft");
        CFRelease(found);
        // A side chat composer in the same window does not make the draft ambiguous.
        input[@"AXValue"]=@"user draft";
        window[@"AXChildren"]=@[input,@{@"AXRole":@"AXTextArea",@"AXValue":@""}];
        found=composerWithText((AXUIElementRef)window,@"user draft",NULL);
        check(found && CFEqual(found,(CFTypeRef)input),"draft beside a side chat was not found");
        CFRelease(found);
        // Fixture elements are dictionaries; CFEqual compares their contents.
        window[@"AXChildren"]=@[input,@{@"AXRole":@"AXTextArea",@"AXValue":@"user draft",@"fixture_id":@2}];
        check(!composerWithText((AXUIElementRef)window,@"user draft",&diagnostic),"two matching composers accepted");
        check([diagnostic containsString:@"matches=2"],"ambiguous input diagnostic missing");
        window[@"AXChildren"]=@[input,input];
        found=composerWithText((AXUIElementRef)window,@"user draft",&diagnostic);
        check(found && CFEqual(found,(CFTypeRef)input) && [diagnostic containsString:@"inputs=2,matches=1"],"repeated reference to one composer treated as ambiguous");
        CFRelease(found);
        // Five references to a single field must remain five matches but have
        // one identity. The report includes only lengths, never user text.
        input[@"AXValue"]=@"private draft must never be logged";
        input[@"AXTitle"]=@"private title must never be logged";
        CGPoint point={42,80}; CGSize size={300,100};
        input[@"AXPosition"]=[(id)AXValueCreate(kAXValueCGPointType,&point) autorelease];
        input[@"AXSize"]=[(id)AXValueCreate(kAXValueCGSizeType,&size) autorelease];
        input[@"AXFocused"]=@YES;
        input[@"AXParent"]=@{@"AXRole":@"AXGroup",@"AXTitle":@"private parent title"};
        window[@"AXChildren"]=@[input,input,input,input,input];
        NSDictionary *report=composerInspection((AXUIElementRef)window);
        check([report[@"inputs"] intValue]==5 && [report[@"reported_unique_nodes"] intValue]==1,"duplicate references not distinguished");
        check([report[@"traversal_budget_ok"] boolValue] && [report[@"details_budget_ok"] boolValue],"inspection incorrectly exceeded budget");
        NSDictionary *match=report[@"matches"][0];
        check([match[@"node"] intValue]==1 && [match[@"frame"][@"x"] intValue]==42 && [match[@"focused"] boolValue],"input evidence missing");
        check([match[@"hidden"] isEqual:[NSNull null]],"unsupported visibility guessed");
        check([match[@"ancestors"][0][@"role"] isEqual:@"AXGroup"],"ancestor structure missing");
        NSData *json=[NSJSONSerialization dataWithJSONObject:report options:0 error:nil];
        NSString *encoded=[[[NSString alloc] initWithData:json encoding:NSUTF8StringEncoding] autorelease];
        check(json && ![encoded containsString:@"private"],"diagnostic leaked UI text");
        window[@"AXChildren"]=@[input,@{@"AXRole":@"AXTextArea",@"fixture_id":@2},@{@"AXRole":@"AXTextArea",@"fixture_id":@3},@{@"AXRole":@"AXTextArea",@"fixture_id":@4},@{@"AXRole":@"AXTextArea",@"fixture_id":@5}];
        report=composerInspection((AXUIElementRef)window);
        check([report[@"inputs"] intValue]==5 && [report[@"reported_unique_nodes"] intValue]==5,"distinct fields collapsed");
        check(posted==2,"inspection sent keyboard input");
        window[@"AXChildren"]=@[search];
        check(!composerWithText((AXUIElementRef)window,@"",NULL),"ordinary text field mistaken for composer");
        // Only a composer that visibly shows other text proves Desktop took the
        // draft; an unreadable value leaves the outcome unknown.
        sendInput=[@{@"AXRole":@"AXTextArea",@"fixture_id":@9} mutableCopy];
        NSDictionary *sendWindow=@{@"AXRole":@"AXWindow",@"AXChildren":@[sendInput]};
        NSDictionary *app=@{@"AXFocusedWindow":sendWindow,@"AXFocusedUIElement":sendInput};
        for(int cleared=0;cleared<2;cleared++) {
            sendInput[@"AXValue"]=@"send me";
            valueAfterSend=cleared?@"":nil;
            BrodgeDraft *d=calloc(1,sizeof(BrodgeDraft));
            d->pid=42; d->prompt=strdup("send me");
            d->app=(AXUIElementRef)CFRetain((CFTypeRef)app);
            d->window=(AXUIElementRef)CFRetain((CFTypeRef)sendWindow);
            d->input=(AXUIElementRef)CFRetain((CFTypeRef)sendInput);
            char *error=NULL;
            int status=brodgeSubmitDraft((uintptr_t)d,&error);
            check(status==(cleared?0:2),cleared?"cleared composer not treated as sent":"unreadable composer treated as sent");
            check(cleared || (error && strcmp(error,"desktop-composer-unreadable-after-send")==0),"unreadable composer outcome not reported");
            free(error); brodgeCloseDraft((uintptr_t)d);
        }
        check(posted==6,"each submission must post exactly one key pair");
        sendInput=nil;
        deadline=0;
        report=composerInspection((AXUIElementRef)window);
        check(![report[@"traversal_budget_ok"] boolValue],"timeout passed as complete evidence");
        [window release]; [input release];
    }
    return 0;
}

`, native)
	dir := t.TempDir()
	fixture := filepath.Join(dir, "composer.m")
	if err := os.WriteFile(fixture, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "composer-test")
	cmd := exec.Command("clang", "-framework", "AppKit", "-framework", "ApplicationServices", fixture, "-o", binary)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile native fixture: %v\n%s", err, output)
	}
	if output, err := exec.Command(binary).CombinedOutput(); err != nil {
		t.Fatalf("native selector: %v\n%s", err, output)
	}
}

func TestComposerInspectionDoesNotRunDuringCreationOrAfterCancel(t *testing.T) {
	a := &Agent{}
	a.creationMu.Lock()
	if _, err := a.InspectConversationComposer(context.Background()); err == nil {
		t.Fatal("inspection allowed during creation")
	}
	a.creationMu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.InspectConversationComposer(ctx); err != context.Canceled {
		t.Fatalf("cancelled inspection: %v", err)
	}
}
