package ci

import (
	"fmt"
	"regexp"
	"strings"
)

// SyntaxError is a rules:if parse error; Pos is a 0-based byte offset.
type SyntaxError struct {
	Pos int
	Msg string
}

func (e *SyntaxError) Error() string {
	return fmt.Sprintf("syntax error at position %d: %s", e.Pos, e.Msg)
}

// Expr is a parsed rules:if expression.
type Expr struct{ root node }

type node interface {
	eval(vars map[string]string) bool
}

type operand struct {
	variable string // set for $VAR
	lit      string // set for string literal
	isVar    bool
}

func (o operand) val(vars map[string]string) string {
	if o.isVar {
		return vars[o.variable]
	}
	return o.lit
}

type (
	orNode  struct{ l, r node }
	andNode struct{ l, r node }
	truthy  struct{ o operand }
	cmpNode struct {
		l, r operand
		op   string
	}
	reNode struct {
		l   operand
		re  *regexp.Regexp
		neg bool
	}
)

func (n orNode) eval(v map[string]string) bool  { return n.l.eval(v) || n.r.eval(v) }
func (n andNode) eval(v map[string]string) bool { return n.l.eval(v) && n.r.eval(v) }
func (n truthy) eval(v map[string]string) bool  { return n.o.val(v) != "" }
func (n cmpNode) eval(v map[string]string) bool {
	return (n.l.val(v) == n.r.val(v)) == (n.op == "==")
}
func (n reNode) eval(v map[string]string) bool { return n.re.MatchString(n.l.val(v)) != n.neg }

// Eval evaluates the expression against vars (missing variables are empty).
func (e *Expr) Eval(vars map[string]string) bool { return e.root.eval(vars) }

type token struct {
	kind string // var, str, re, op, ( , ), eof
	text string
	pos  int
}

func lex(s string) ([]token, error) {
	var toks []token
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t':
			i++
		case c == '(' || c == ')':
			toks = append(toks, token{string(c), string(c), i})
			i++
		case c == '$':
			j := i + 1
			for j < len(s) && (s[j] == '_' || s[j] >= '0' && s[j] <= '9' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 'A' && s[j] <= 'Z') {
				j++
			}
			if j == i+1 {
				return nil, &SyntaxError{i, "expected variable name after $"}
			}
			toks = append(toks, token{"var", s[i+1 : j], i})
			i = j
		case c == '\'' || c == '"':
			j := strings.IndexByte(s[i+1:], c)
			if j < 0 {
				return nil, &SyntaxError{i, "unterminated string"}
			}
			toks = append(toks, token{"str", s[i+1 : i+1+j], i})
			i += j + 2
		case c == '/':
			j := i + 1
			for j < len(s) && s[j] != '/' {
				if s[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(s) {
				return nil, &SyntaxError{i, "unterminated regex"}
			}
			toks = append(toks, token{"re", s[i+1 : j], i})
			i = j + 1
		case strings.HasPrefix(s[i:], "&&"), strings.HasPrefix(s[i:], "||"), strings.HasPrefix(s[i:], "=="),
			strings.HasPrefix(s[i:], "!="), strings.HasPrefix(s[i:], "=~"), strings.HasPrefix(s[i:], "!~"):
			toks = append(toks, token{"op", s[i : i+2], i})
			i += 2
		default:
			return nil, &SyntaxError{i, fmt.Sprintf("unexpected character %q", c)}
		}
	}
	return toks, nil
}

type exprParser struct {
	toks []token
	i    int
	end  int
}

func (p *exprParser) peek() token {
	if p.i < len(p.toks) {
		return p.toks[p.i]
	}
	return token{"eof", "", p.end}
}

// ParseExpr parses a rules:if expression once; use Eval many times.
func ParseExpr(s string) (*Expr, error) {
	toks, err := lex(s)
	if err != nil {
		return nil, err
	}
	p := &exprParser{toks: toks, end: len(s)}
	n, err := p.or()
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind != "eof" {
		return nil, &SyntaxError{t.pos, fmt.Sprintf("unexpected %q", t.text)}
	}
	return &Expr{n}, nil
}

func (p *exprParser) or() (node, error) {
	l, err := p.and()
	for err == nil && p.peek().text == "||" && p.peek().kind == "op" {
		p.i++
		var r node
		if r, err = p.and(); err == nil {
			l = orNode{l, r}
		}
	}
	return l, err
}

func (p *exprParser) and() (node, error) {
	l, err := p.primary()
	for err == nil && p.peek().text == "&&" && p.peek().kind == "op" {
		p.i++
		var r node
		if r, err = p.primary(); err == nil {
			l = andNode{l, r}
		}
	}
	return l, err
}

func (p *exprParser) operand() (operand, error) {
	t := p.peek()
	switch t.kind {
	case "var":
		p.i++
		return operand{variable: t.text, isVar: true}, nil
	case "str":
		p.i++
		return operand{lit: t.text}, nil
	}
	return operand{}, &SyntaxError{t.pos, "expected $VAR or string"}
}

func (p *exprParser) primary() (node, error) {
	if p.peek().kind == "(" {
		p.i++
		n, err := p.or()
		if err != nil {
			return nil, err
		}
		if t := p.peek(); t.kind != ")" {
			return nil, &SyntaxError{t.pos, "expected )"}
		}
		p.i++
		return n, nil
	}
	l, err := p.operand()
	if err != nil {
		return nil, err
	}
	t := p.peek()
	if t.kind != "op" || t.text == "&&" || t.text == "||" {
		return truthy{l}, nil
	}
	p.i++
	if t.text == "=~" || t.text == "!~" {
		r := p.peek()
		if r.kind != "re" {
			return nil, &SyntaxError{r.pos, "expected /regex/"}
		}
		re, err := regexp.Compile(r.text)
		if err != nil {
			return nil, &SyntaxError{r.pos, "invalid regex: " + err.Error()}
		}
		p.i++
		return reNode{l, re, t.text == "!~"}, nil
	}
	r, err := p.operand()
	if err != nil {
		return nil, err
	}
	return cmpNode{l, r, t.text}, nil
}
