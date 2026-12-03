package track

// 稠密 Jonker–Volgenant 求解器按 gatagat/lap v0.5.12 移植。
// 输入的每一行是一条轨迹，每一列是一个检测。求解目标是所有配对的总代价最小。
// Copyright (c) 2012-2024, Tomas Kazmar. BSD-2-Clause，见 LICENSE.lap。

const largeCost = 1_000_000

// assignment 同时保留匹配对和两侧的未匹配索引，索引均对应传入矩阵。
type assignment struct {
	matches [][2]int
	rows    []int
	cols    []int
}

// assign 用虚拟行列给每条轨迹和每个检测一个不匹配的选择。
// 放弃一对配对，两边各付 limit/2，让求解器一起比较匹配和放弃的总代价。
func assign(costs [][]float64, cols int, limit float64) assignment {
	rows := len(costs)
	var result assignment
	if rows == 0 || cols == 0 {
		for i := range rows {
			result.rows = append(result.rows, i)
		}
		for j := range cols {
			result.cols = append(result.cols, j)
		}
		return result
	}

	size := rows + cols
	square := make([][]float64, size)
	// 左上角是真实配对，右下角是虚拟对虚拟，代价为零。其余位置表示放弃匹配。
	for i := range square {
		square[i] = make([]float64, size)
		for j := range square[i] {
			if i < rows || j < cols {
				square[i][j] = limit / 2
			}
		}
		if i < rows {
			copy(square[i][:cols], costs[i])
		}
	}
	rowMatch, colMatch := solveLAPJV(square)
	for i, j := range rowMatch[:rows] {
		if j < cols {
			result.matches = append(result.matches, [2]int{i, j})
		} else {
			result.rows = append(result.rows, i)
		}
	}
	for j, i := range colMatch[:cols] {
		if i >= rows {
			result.cols = append(result.cols, j)
		}
	}
	return result
}

// solveLAPJV 用每列的价格调整比较时的代价，先建立一批匹配。
// 剩余行沿最短路径重新安排已有配对。保留旧库扫描顺序可以复现等代价时的选择。
func solveLAPJV(cost [][]float64) ([]int, []int) {
	n := len(cost)
	x, y, free := make([]int, n), make([]int, n), make([]int, n)
	price := make([]float64, n)
	count := reduceColumns(cost, x, y, price, free)
	for pass := 0; pass < 2 && count > 0; pass++ {
		count = reduceRows(cost, x, y, price, free[:count])
	}
	pred, columns, distance := make([]int, n), make([]int, n), make([]float64, n)
	for _, start := range free[:count] {
		column := shortestPath(cost, start, y, price, pred, columns, distance)
		// 从空闲列倒着替换原配对，直到起始的空闲行也获得一列。
		for {
			row := pred[column]
			y[column] = row
			column, x[row] = x[row], column
			if row == start {
				break
			}
		}
	}
	return x, y
}

// reduceColumns 先让各列选代价最低的行。多个列选中同一行时，优先保留较靠后的列。
func reduceColumns(cost [][]float64, x, y []int, price []float64, free []int) int {
	n := len(cost)
	duplicate := make([]bool, n)
	for i := range n {
		x[i], price[i] = -1, largeCost
	}
	for i, row := range cost {
		for j, value := range row {
			if value < price[j] {
				price[j], y[j] = value, i
			}
		}
	}
	for j := n - 1; j >= 0; j-- {
		i := y[j]
		if x[i] < 0 {
			x[i] = j
		} else {
			duplicate[i], y[j] = true, -1
		}
	}
	count := 0
	for i, j := range x {
		if j < 0 {
			free[count] = i
			count++
		} else if !duplicate[i] {
			// 这行还有其他列可选。下调当前列的价格，直到它的调整后代价追平次优选择。
			next := float64(largeCost)
			for k, value := range cost[i] {
				if k != j {
					next = min(next, value-price[k])
				}
			}
			price[j] -= next
		}
	}
	return count
}

// reduceRows 给空闲行找调整后代价最低的两列。选中的列已有配对时，
// 原来占该列的行可以立即重试，也可以留到下一轮处理。
func reduceRows(cost [][]float64, x, y []int, price []float64, free []int) int {
	current, deferred, steps := 0, 0, 0
	for current < len(free) {
		row := free[current]
		current++
		steps++
		best, next := 0, -1
		firstCost, secondCost := cost[row][0]-price[0], float64(largeCost)
		for j := 1; j < len(price); j++ {
			value := cost[row][j] - price[j]
			if value < secondCost {
				if value < firstCost {
					next, secondCost = best, firstCost
					best, firstCost = j, value
				} else {
					next, secondCost = j, value
				}
			}
		}

		previous := y[best]
		reduced := price[best] - (secondCost - firstCost)
		lowered := reduced < price[best]
		// 与旧库相同，限制来回挤占同一列的次数，剩余行交给增广路径。
		if steps < current*len(price) {
			if lowered {
				price[best] = reduced
			} else if previous >= 0 && next >= 0 {
				best, previous = next, y[next]
			}
			if previous >= 0 && lowered {
				current--
				free[current] = previous
				previous = -1
			}
		}
		if previous >= 0 {
			free[deferred] = previous
			deferred++
		}
		x[row], y[best] = best, row
	}
	return deferred
}

// nearestColumns 把代价最小的列挪进待扫描区，保留旧版处理等代价的交换顺序。
func nearestColumns(lo int, distance []float64, columns []int) int {
	hi := lo + 1
	best := distance[columns[lo]]
	for k := hi; k < len(columns); k++ {
		j := columns[k]
		if distance[j] <= best {
			if distance[j] < best {
				hi, best = lo, distance[j]
			}
			columns[k], columns[hi] = columns[hi], j
			hi++
		}
	}
	return hi
}

// scanColumns 从待扫描的列转到它已匹配的行，再检查经这行能否更便宜地到达其他列。
// 找到同样代价的空闲列时，可以立即结束搜索。
func scanColumns(cost [][]float64, lo, hi int, y []int, price []float64, pred, columns []int, distance []float64) (int, int, int) {
	start, end := lo, hi
	for lo != hi {
		column := columns[lo]
		lo++
		row, best := y[column], distance[column]
		offset := cost[row][column] - price[column] - best
		for k := hi; k < len(columns); k++ {
			j := columns[k]
			value := cost[row][j] - price[j] - offset
			if value < distance[j] {
				distance[j], pred[j] = value, row
				if value == best {
					if y[j] < 0 {
						return j, start, end
					}
					columns[k], columns[hi] = columns[hi], j
					hi++
				}
			}
		}
	}
	return -1, lo, hi
}

// shortestPath 按总代价从低到高扩展搜索，直到找到空闲列。
// pred 记录到达每一列时经过的行，求解器靠它回溯和调整匹配。
func shortestPath(cost [][]float64, start int, y []int, price []float64, pred, columns []int, distance []float64) int {
	for j := range columns {
		columns[j], pred[j], distance[j] = j, start, cost[start][j]-price[j]
	}
	lo, hi, ready, final := 0, 0, 0, -1
	for final < 0 {
		if lo == hi {
			ready = lo
			hi = nearestColumns(lo, distance, columns)
			for _, j := range columns[lo:hi] {
				if y[j] < 0 {
					final = j
				}
			}
		}
		if final < 0 {
			final, lo, hi = scanColumns(cost, lo, hi, y, price, pred, columns, distance)
		}
	}
	best := distance[columns[lo]]
	for _, j := range columns[:ready] {
		price[j] += distance[j] - best
	}
	return final
}
