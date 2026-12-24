package pdfpages

import (
	"context"
	"errors"
	"io"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// countIn 在这个进程里数（只由 RunIfCounter 用）。
func countIn(file io.ReadSeeker) (int, error) {
	config := model.NewStatelessConfiguration() // 不在主目录里建它的配置文件
	config.ValidationMode = model.ValidationRelaxed
	config.Limits.MaxDecodeBytes = 32 << 20
	config.Limits.MaxObjectCount = 500_000
	parsed, err := api.ReadContext(context.Background(), file, config)
	if err != nil {
		if errors.Is(err, pdfcpu.ErrEncrypted) || errors.Is(err, pdfcpu.ErrWrongPassword) || errors.Is(err, pdfcpu.ErrPermissionDenied) || errors.Is(err, pdfcpu.ErrOwnerPasswordRequired) {
			return 0, ErrEncrypted
		}
		return 0, err
	}
	if parsed.Encrypt != nil { // 空密码打得开的也不收：模型那边只收没加密的
		return 0, ErrEncrypted
	}
	root, err := parsed.Pages()
	if err != nil {
		return 0, err
	}
	tree := pageTree{parsed: parsed, above: map[int]bool{}}
	tree.walk(*root, true)
	if tree.steps > maxSteps {
		return 0, errors.New("页的目录绕来绕去，数不完")
	}
	return tree.pages, nil
}

// maxSteps 是数一份最多看多少个节点：没有页、只在里面绕的也停得下来。定值
const maxSteps = 40 * MaxPages

// pageTree 走一遍页的目录。同一页、同一枝列了几次就算几次（几张空白页常共用一页；别的程序也这么算），只有指回自己上级的不走；
// 说不准的（没了的、坏了的、写着是一页又带着下一级的）宁可多算：少算了，主人看到的钱就少写了。
type pageTree struct {
	parsed       *model.Context
	above        map[int]bool // 现在这一枝的各级上级（对象编号）
	steps, pages int          // 看了几个节点、一共数到几页
}

func (t *pageTree) done() bool { return t.steps > maxSteps || t.pages >= MaxPages }

// walk 数 next 这个节点下面的页；目录的根下面什么都没有时是零页，别的节点至少算一页。
func (t *pageTree) walk(next types.Object, isRoot bool) {
	if t.steps++; t.done() {
		return
	}
	if at, ok := next.(types.IndirectRef); ok {
		number := at.ObjectNumber.Value()
		if t.above[number] {
			return
		}
		t.above[number] = true
		defer delete(t.above, number)
	}
	var kids types.Array
	if node, err := t.parsed.DereferenceDict(next); err == nil && node != nil {
		if children, isBranch := node.Find("Kids"); isBranch {
			kids, _ = t.parsed.DereferenceArray(children)
		}
	}
	before := t.pages
	for _, kid := range kids {
		if t.done() {
			return
		}
		t.walk(kid, false)
	}
	if t.pages == before && !isRoot {
		t.pages++
	}
}
