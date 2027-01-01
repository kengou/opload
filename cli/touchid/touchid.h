// A prompt is an LAContext. Closing it from another thread ends the question.
void *opload_prompt_new(void);
long opload_prompt_ask(void *prompt, const char *reason);
void opload_prompt_close(void *prompt);
void opload_prompt_free(void *prompt);
