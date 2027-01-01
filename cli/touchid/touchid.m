#import <Foundation/Foundation.h>
#import <LocalAuthentication/LocalAuthentication.h>
#include "touchid.h"

void *opload_prompt_new(void) {
  LAContext *context = [LAContext new];
  // An unlock of the Mac moments ago is no answer to this question.
  context.touchIDAuthenticationAllowableReuseDuration = 0;
  return (void *)CFBridgingRetain(context);
}

// 0 when confirmed, else the code of the LAError. The answer comes on a queue of
// the framework, so no run loop is needed.
long opload_prompt_ask(void *prompt, const char *reason) {
  @autoreleasepool {
    LAContext *context = (__bridge LAContext *)prompt;
    NSString *text = [NSString stringWithUTF8String:reason];
    if (text.length == 0) return LAErrorInvalidContext; // it would raise an exception
    __block long code = LAErrorAuthenticationFailed;
    dispatch_semaphore_t answered = dispatch_semaphore_create(0);
    [context evaluatePolicy:LAPolicyDeviceOwnerAuthentication
            localizedReason:text
                      reply:^(BOOL ok, NSError *error) {
                        code = ok ? 0 : (error.code != 0 ? error.code : LAErrorAuthenticationFailed);
                        dispatch_semaphore_signal(answered);
                      }];
    dispatch_semaphore_wait(answered, DISPATCH_TIME_FOREVER);
    return code;
  }
}

void opload_prompt_close(void *prompt) {
  @autoreleasepool {
    [(__bridge LAContext *)prompt invalidate];
  }
}

void opload_prompt_free(void *prompt) { CFRelease(prompt); }
