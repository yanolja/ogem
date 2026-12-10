export type TokenKind = 'kw' | 'str' | 'num' | 'cmt' | 'fn' | 'type' | 'punct' | 'plain';

export interface HighlightToken {
  kind: TokenKind;
  value: string;
}

const JS_KEYWORDS = new Set([
  'async',
  'await',
  'break',
  'case',
  'catch',
  'class',
  'const',
  'continue',
  'default',
  'delete',
  'else',
  'export',
  'extends',
  'false',
  'finally',
  'for',
  'from',
  'function',
  'if',
  'import',
  'in',
  'instanceof',
  'interface',
  'let',
  'new',
  'null',
  'of',
  'return',
  'static',
  'switch',
  'this',
  'throw',
  'true',
  'try',
  'type',
  'typeof',
  'undefined',
  'var',
  'void',
  'while',
]);

const PY_KEYWORDS = new Set([
  'and',
  'as',
  'assert',
  'async',
  'await',
  'break',
  'class',
  'continue',
  'def',
  'del',
  'elif',
  'else',
  'except',
  'False',
  'finally',
  'for',
  'from',
  'global',
  'if',
  'import',
  'in',
  'is',
  'lambda',
  'None',
  'not',
  'or',
  'pass',
  'raise',
  'return',
  'True',
  'try',
  'while',
  'with',
  'yield',
]);

const SQL_KEYWORDS = new Set([
  'SELECT',
  'FROM',
  'WHERE',
  'JOIN',
  'LEFT',
  'RIGHT',
  'INNER',
  'OUTER',
  'ON',
  'GROUP',
  'BY',
  'ORDER',
  'LIMIT',
  'OFFSET',
  'AS',
  'AND',
  'OR',
  'NOT',
  'IN',
  'IS',
  'NULL',
  'CREATE',
  'INDEX',
  'CONCURRENTLY',
  'TABLE',
  'INSERT',
  'INTO',
  'VALUES',
  'UPDATE',
  'SET',
  'DELETE',
  'HAVING',
  'DESC',
  'ASC',
  'DISTINCT',
  'WITH',
  'INTERVAL',
  'CURRENT_DATE',
  'NOW',
  'SUM',
  'COUNT',
  'AVG',
  'MAX',
  'MIN',
]);

const SH_KEYWORDS = new Set([
  'curl',
  'export',
  'ogem',
  'claude',
  'echo',
  'if',
  'then',
  'fi',
  'for',
  'do',
  'done',
  'case',
  'esac',
  'return',
  'exit',
  'run',
]);

const GO_KEYWORDS = new Set([
  'break',
  'case',
  'chan',
  'const',
  'continue',
  'default',
  'defer',
  'else',
  'fallthrough',
  'for',
  'func',
  'go',
  'goto',
  'if',
  'import',
  'interface',
  'map',
  'package',
  'range',
  'return',
  'select',
  'struct',
  'switch',
  'type',
  'var',
  'true',
  'false',
  'nil',
]);

function normalizeLang(lang: string): 'js' | 'py' | 'sh' | 'json' | 'sql' | 'go' | 'plain' {
  const l = (lang || '').trim().toLowerCase();
  if (l === 'ts' || l === 'tsx' || l === 'typescript' || l === 'js' || l === 'jsx' || l === 'javascript' || l === 'anthropic') {
    return 'js';
  }
  if (l === 'py' || l === 'python') return 'py';
  if (l === 'sh' || l === 'bash' || l === 'shell' || l === 'zsh' || l === 'curl' || l === 'claudecode') {
    return 'sh';
  }
  if (l === 'json' || l === 'jsonc') return 'json';
  if (l === 'sql' || l === 'postgres' || l === 'postgresql') return 'sql';
  if (l === 'go' || l === 'golang') return 'go';
  return 'plain';
}

export function tokenizeCode(code: string, rawLang: string): HighlightToken[] {
  const lang = normalizeLang(rawLang);
  if (lang === 'plain') {
    return [{ kind: 'plain', value: code }];
  }

  const tokens: HighlightToken[] = [];
  const len = code.length;
  let i = 0;

  const push = (kind: TokenKind, value: string) => {
    if (!value) return;
    const prev = tokens[tokens.length - 1];
    if (prev && prev.kind === kind) {
      prev.value += value;
    } else {
      tokens.push({ kind, value });
    }
  };

  while (i < len) {
    const ch = code[i];
    const next = code[i + 1];

    // Line comments
    if ((lang === 'js' || lang === 'go') && ch === '/' && next === '/') {
      const end = code.indexOf('\n', i);
      const slice = end === -1 ? code.slice(i) : code.slice(i, end);
      push('cmt', slice);
      i += slice.length;
      continue;
    }
    if ((lang === 'py' || lang === 'sh') && ch === '#') {
      const end = code.indexOf('\n', i);
      const slice = end === -1 ? code.slice(i) : code.slice(i, end);
      push('cmt', slice);
      i += slice.length;
      continue;
    }
    if (lang === 'sql' && ch === '-' && next === '-') {
      const end = code.indexOf('\n', i);
      const slice = end === -1 ? code.slice(i) : code.slice(i, end);
      push('cmt', slice);
      i += slice.length;
      continue;
    }

    // Block comments /* ... */
    if ((lang === 'js' || lang === 'go' || lang === 'sql') && ch === '/' && next === '*') {
      const end = code.indexOf('*/', i + 2);
      const slice = end === -1 ? code.slice(i) : code.slice(i, end + 2);
      push('cmt', slice);
      i += slice.length;
      continue;
    }

    // Strings (single, double, template)
    if (ch === '"' || ch === "'" || (lang === 'js' && ch === '`')) {
      const quote = ch;
      let j = i + 1;
      while (j < len) {
        if (code[j] === '\\' && j + 1 < len) {
          j += 2;
          continue;
        }
        if (code[j] === quote) {
          j += 1;
          break;
        }
        if (quote !== '`' && code[j] === '\n') {
          break;
        }
        j += 1;
      }
      const rawStr = code.slice(i, j);
      if (lang === 'json') {
        // Distinguish JSON keys vs string values
        let k = j;
        while (k < len && (code[k] === ' ' || code[k] === '\t')) k += 1;
        push(code[k] === ':' ? 'fn' : 'str', rawStr);
      } else {
        push('str', rawStr);
      }
      i = j;
      continue;
    }

    // Shell flags (-H, --base-url) & env vars ($OGEM_API_KEY)
    if (lang === 'sh') {
      if (ch === '$') {
        let j = i + 1;
        while (j < len && /[A-Za-z0-9_{}]/.test(code[j])) j += 1;
        push('fn', code.slice(i, j));
        i = j;
        continue;
      }
      if (ch === '-' && (i === 0 || /\s/.test(code[i - 1])) && /[A-Za-z-]/.test(next || '')) {
        let j = i + 1;
        while (j < len && /[A-Za-z0-9_-]/.test(code[j])) j += 1;
        push('kw', code.slice(i, j));
        i = j;
        continue;
      }
    }

    // Numbers
    if (/[0-9]/.test(ch) && (i === 0 || !/[A-Za-z_$]/.test(code[i - 1]))) {
      let j = i + 1;
      while (j < len && /[0-9._xXa-fA-FeE]/.test(code[j])) j += 1;
      push('num', code.slice(i, j));
      i = j;
      continue;
    }

    // Identifiers & keywords
    if (/[A-Za-z_$]/.test(ch)) {
      let j = i + 1;
      while (j < len && /[A-Za-z0-9_$]/.test(code[j])) j += 1;
      const word = code.slice(i, j);
      const afterWord = code[j];

      if (lang === 'json') {
        if (word === 'true' || word === 'false' || word === 'null') {
          push('kw', word);
        } else {
          push('plain', word);
        }
      } else if (lang === 'sql') {
        if (SQL_KEYWORDS.has(word.toUpperCase())) {
          push('kw', word);
        } else if (afterWord === '(') {
          push('fn', word);
        } else {
          push('plain', word);
        }
      } else if (lang === 'py') {
        if (PY_KEYWORDS.has(word)) {
          push('kw', word);
        } else if (afterWord === '(') {
          push('fn', word);
        } else if (/^[A-Z][A-Za-z0-9_]*$/.test(word)) {
          push('type', word);
        } else {
          push('plain', word);
        }
      } else if (lang === 'sh') {
        if (SH_KEYWORDS.has(word)) {
          push('kw', word);
        } else {
          push('plain', word);
        }
      } else if (lang === 'go') {
        if (GO_KEYWORDS.has(word)) {
          push('kw', word);
        } else if (afterWord === '(') {
          push('fn', word);
        } else if (/^[A-Z][A-Za-z0-9_]*$/.test(word)) {
          push('type', word);
        } else {
          push('plain', word);
        }
      } else {
        // js / ts
        if (JS_KEYWORDS.has(word)) {
          push('kw', word);
        } else if (afterWord === '(') {
          push('fn', word);
        } else if (/^[A-Z][A-Za-z0-9_]*$/.test(word)) {
          push('type', word);
        } else {
          push('plain', word);
        }
      }
      i = j;
      continue;
    }

    // Punctuation
    if (/[{}()[\].,:;+-/*=<>!&|?\\]/.test(ch)) {
      push('punct', ch);
      i += 1;
      continue;
    }

    push('plain', ch);
    i += 1;
  }

  return tokens;
}
