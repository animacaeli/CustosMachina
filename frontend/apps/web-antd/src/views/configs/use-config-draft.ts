import type { ConfigFormat } from '#/utils/config-format';

import { computed, shallowRef } from 'vue';

import { convertViewWithComments } from '#/utils/config-format';

// 文件原文与当前视图分开保存。只浏览另一种格式不会把格式化后的文本写回文件。
export function useConfigDraft() {
  const format = shallowRef<ConfigFormat>('yaml');
  const viewFormat = shallowRef<ConfigFormat>('yaml');
  const content = shallowRef('');
  const draft = shallowRef('');
  const editorText = shallowRef('');
  const rendered = shallowRef('');
  const viewConvertError = shallowRef('');
  const dirty = computed(
    () => draft.value !== content.value || editorText.value !== rendered.value,
  );

  function render(source: string, view: ConfigFormat, text: string) {
    draft.value = source;
    viewFormat.value = view;
    editorText.value = text;
    rendered.value = text;
    viewConvertError.value = '';
  }

  function resetDraft(source: string, original: ConfigFormat) {
    format.value = original;
    content.value = source;
    render(source, original, source);
  }

  function importDraft(source: string) {
    const text = convertViewWithComments(
      format.value,
      viewFormat.value,
      source,
    );
    if (text === null) {
      render(source, format.value, source);
      viewConvertError.value = '导入内容无法转换，已保留原文，请检查语法。';
    } else {
      render(source, viewFormat.value, text);
    }
  }

  function sourceText() {
    if (editorText.value === rendered.value) return draft.value;
    return convertViewWithComments(
      viewFormat.value,
      format.value,
      editorText.value,
    );
  }

  function switchView(next: ConfigFormat) {
    if (next === viewFormat.value) return;
    const source = sourceText();
    const text =
      source === null
        ? null
        : convertViewWithComments(format.value, next, source);
    if (source === null || text === null) {
      viewConvertError.value =
        '格式转换失败，已保留当前草稿。请检查语法后重试。';
      return;
    }
    render(source, next, text);
  }

  return {
    content,
    dirty,
    editorText,
    importDraft,
    resetDraft,
    sourceText,
    switchView,
    viewConvertError,
    viewFormat,
  };
}
