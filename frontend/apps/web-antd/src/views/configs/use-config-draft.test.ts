import { describe, expect, it } from 'vitest';

import { useConfigDraft } from './use-config-draft';

describe('配置文件草稿', () => {
  it('手工编辑跨视图保留原格式和空行，返回时仍需保存', () => {
    const d = useConfigDraft();
    d.resetDraft('port: 8080\n', 'yaml');
    d.editorText.value = '# 服务\nport: 9090\n\n';
    d.switchView('json');
    expect(d.editorText.value).toContain('9090');
    d.switchView('yaml');
    expect(d.editorText.value).toBe('# 服务\nport: 9090\n\n');
    expect(d.dirty.value).toBe(true);
    expect(d.content.value).toBe('port: 8080\n');
  });

  it('在转换视图继续编辑，语法错误阻止切换并保留错误现场', () => {
    const d = useConfigDraft();
    d.resetDraft('port: 8080\n', 'yaml');
    d.switchView('json');
    expect(d.dirty.value).toBe(false);
    d.editorText.value = '{"port":';
    d.switchView('yaml');
    expect(d.viewFormat.value).toBe('json');
    expect(d.editorText.value).toBe('{"port":');
    expect(d.viewConvertError.value).toBeTruthy();
    expect(d.sourceText()).toBeNull();
    d.editorText.value = '{"port": 9000}';
    d.switchView('yaml');
    expect(d.editorText.value).toContain('9000');
    expect(d.viewConvertError.value).toBe('');
    expect(d.dirty.value).toBe(true);
  });

  it('导入后仅浏览其他格式不会改变源文件，换文件不会沿用草稿', () => {
    const d = useConfigDraft();
    d.resetDraft('PORT=8080\n', 'env');
    d.switchView('json');
    d.importDraft('PORT=9000\n\n');
    expect(d.sourceText()).toBe('PORT=9000\n\n');
    d.resetDraft('', 'yaml');
    expect(d.editorText.value).toBe('');
    expect(d.dirty.value).toBe(false);
  });
});
