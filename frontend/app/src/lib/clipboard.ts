// navigator.clipboard is undefined outside secure contexts, e.g. a
// self-hosted dashboard served over plain HTTP, so fall back to execCommand.
export async function copyTextToClipboard(text: string): Promise<void> {
  if (navigator.clipboard) {
    await navigator.clipboard.writeText(text);
    return;
  }

  const textarea = document.createElement('textarea');
  textarea.value = text;
  textarea.setAttribute('readonly', '');
  textarea.style.position = 'fixed';
  textarea.style.opacity = '0';
  document.body.append(textarea);
  textarea.select();
  try {
    if (!document.execCommand('copy')) {
      throw new Error('Copying to the clipboard failed');
    }
  } finally {
    document.body.removeChild(textarea);
  }
}
